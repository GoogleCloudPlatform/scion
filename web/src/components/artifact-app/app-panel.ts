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
  APP_ACTION_MODIFY,
  MAX_APP_STRING_LENGTH,
  isTerminalAppRequestState,
  listArtifactAppRequests,
  resolveActionConfirmation,
  safeAppErrorMessage,
  type AppActionContract,
  type AppOwnerAvailability,
  type AppViewerRequestProjection,
} from '../../client/artifacts-app.js';
import { formatRelative } from '../../utils/time.js';
import type { AppDiagnosticCode } from './app-controller.js';
import { matchZeroInputStatusAction } from './kit/index.js';
import './web-status-check-adapter.js';

@customElement('scion-app-panel')
export class ScionAppPanel extends LitElement {
  @property({ type: String }) artifactId = '';
  @property({ type: Number }) viewedSeq = 0;
  @property({ type: Boolean }) isCurrentVersion = true;
  @property({ type: String }) ownerDisplayName = '';
  @property({ type: String }) ownerAvailability: AppOwnerAvailability | '' = '';
  @property({ type: Boolean }) ownerWaking = false;
  @property({ type: Boolean }) liveChecking = false;
  @property({ type: Boolean }) ownerResuming = false;
  @property({ attribute: false }) actions: AppActionContract[] = [];
  @property({ type: Boolean }) appEnabled = false;
  @property({ type: Boolean }) bridgeReady = false;
  @property({ type: Boolean }) bridgeTimedOut = false;
  @property({ type: Boolean }) appSupported = false;
  @property({ type: String }) diagnostic: AppDiagnosticCode = '';
  @property({ type: Boolean }) bindingExpired = false;
  @property({ type: Boolean }) sessionRecovering = false;
  @property({ type: String }) sessionRecoveryError = '';
  @property({ attribute: false }) activeRequest: AppViewerRequestProjection | null = null;
  @property({ type: Boolean }) polling = false;
  @property({ type: String }) statusError = '';
  @property({ type: Boolean }) stateDeclared = false;
  @property({ type: Boolean }) autoConfirm = false;
  @property({ type: String }) autoConfirmPausedReason = '';
  @property({ type: Boolean }) canModify = false;
  @property({ type: Boolean }) modifyComposerOpen = false;
  @property({ type: Boolean }) modifySubmitting = false;
  @property({ type: String }) modifyError = '';
  @property({ type: Number }) availableSeq = 0;
  @property({ type: Boolean }) liveRefreshEnabled = false;
  @property({ type: Boolean }) liveRefreshActive = false;
  @property({ type: Boolean }) deferredReload = false;
  @property({ type: Boolean }) refreshing = false;

  @state() private historyOpen = false;
  @state() private historyLoading = false;
  @state() private historyError = '';
  @state() private historyItems: AppViewerRequestProjection[] = [];
  @state() private historyNextCursor = '';
  @state() private modifyDraft = '';

  private historyAbort: AbortController | null = null;

  static override styles = css`
    :host {
      display: block;
    }
    .app-panel {
      margin-top: 1rem;
      border: 1px solid var(--scion-border);
      border-top: 2px solid var(--scion-border-hover);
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
      padding-bottom: 0.5rem;
      border-bottom: 1px solid var(--scion-border-subtle);
    }
    .panel-title-group {
      display: flex;
      flex-direction: column;
      gap: 0.15rem;
    }
    .panel-title {
      display: flex;
      align-items: center;
      gap: 0.45rem;
      font-size: 0.875rem;
      font-weight: 600;
      color: var(--scion-text);
    }
    .panel-subtitle {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }
    .panel-actions {
      display: flex;
      align-items: center;
      gap: 0.4rem;
      flex-wrap: wrap;
    }
    .panel-btn {
      display: inline-flex;
      align-items: center;
      gap: 0.35rem;
      padding: 0.3rem 0.6rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font: inherit;
      font-size: 0.8125rem;
      font-weight: 500;
      cursor: pointer;
    }
    .panel-btn:hover:not(:disabled) {
      background: var(--scion-action-hover-primary-bg);
      border-color: var(--scion-border-hover);
    }
    .panel-btn:focus-visible {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
    }
    .panel-btn[aria-expanded='true'] {
      border-color: var(--scion-primary);
      background: var(--scion-primary-tint);
      color: var(--scion-primary);
    }
    .panel-btn.autoconfirm-on {
      border-color: var(--scion-warning-border);
      background: var(--scion-warning-bg);
      color: var(--scion-warning-text);
    }
    .panel-btn.autoconfirm-on:hover:not(:disabled) {
      background: var(--scion-action-hover-warning-bg);
      border-color: var(--scion-warning-border);
    }
    .panel-btn:disabled {
      opacity: 0.6;
      cursor: not-allowed;
    }
    .sr-only {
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
    .notice-bar {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      flex-wrap: wrap;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-bg);
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }
    .notice-bar-content {
      display: inline-flex;
      align-items: center;
      gap: 0.5rem;
    }
    .notice-bar.warning {
      border-color: var(--scion-warning-border);
      background: var(--scion-warning-bg);
      color: var(--scion-warning-text);
    }
    .notice-bar.reload-banner {
      border-color: var(--scion-primary);
      background: var(--scion-primary-tint);
      color: var(--scion-text);
    }
    .reload-banner-actions {
      display: inline-flex;
      align-items: center;
      gap: 0.4rem;
      flex-wrap: wrap;
    }
    .panel-btn.primary {
      border-color: var(--scion-primary);
      background: var(--scion-primary);
      color: var(--scion-primary-text);
    }
    .panel-btn.primary:hover:not(:disabled) {
      background: var(--scion-primary-hover);
      border-color: var(--scion-primary-hover);
    }
    .modify-composer {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      padding: 0.75rem;
      background: var(--scion-bg);
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }
    .modify-composer-label {
      font-size: 0.8125rem;
      font-weight: 600;
      color: var(--scion-text);
    }
    .modify-composer-hint {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }
    .modify-textarea {
      width: 100%;
      min-height: 4.5rem;
      box-sizing: border-box;
      padding: 0.5rem 0.65rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font: inherit;
      font-size: 0.875rem;
      line-height: 1.45;
      resize: vertical;
    }
    .modify-textarea:focus-visible {
      outline: 2px solid var(--scion-primary);
      outline-offset: 1px;
    }
    .modify-composer-footer {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      flex-wrap: wrap;
    }
    .modify-composer-actions {
      display: inline-flex;
      align-items: center;
      gap: 0.4rem;
    }
    .request-card {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      padding: 0.75rem;
      background: var(--scion-bg);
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
    .result-details {
      margin: 0;
    }
    .result-details summary {
      cursor: pointer;
      font-size: 0.75rem;
      font-weight: 500;
      color: var(--scion-text-muted);
      user-select: none;
    }
    .result-details[open] summary {
      margin-bottom: 0.45rem;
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
      this.modifyDraft = '';
    }
    if (changed.has('modifyComposerOpen') && !this.modifyComposerOpen) {
      this.modifyDraft = '';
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
    if (name === APP_ACTION_MODIFY) return 'Edit app';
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
              ${this.ownerAvailability === 'auto_wake' && req.state === 'queued'
                ? `Waking ${this.ownerDisplayName || 'owning agent'}…`
                : `Waiting for ${this.ownerDisplayName || 'owning agent'}…`}
            </div>`
          : nothing}
        ${resultEntries.length > 0
          ? this.stateDeclared
            ? html`
                <details class="result-details" data-app-result-details>
                  <summary>
                    Response details (${resultEntries.length}
                    ${resultEntries.length === 1 ? 'field' : 'fields'})
                  </summary>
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
                </details>
              `
            : html`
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

  private onRetryClick = (): void => {
    this.dispatchEvent(new CustomEvent('app-panel-retry', { bubbles: true, composed: true }));
  };

  private onRefreshSessionClick = (): void => {
    this.dispatchEvent(
      new CustomEvent('app-panel-refresh-session', { bubbles: true, composed: true })
    );
  };

  private onAutoConfirmToggle = (): void => {
    this.dispatchEvent(
      new CustomEvent<{ enabled: boolean }>('app-panel-autoconfirm-change', {
        detail: { enabled: !this.autoConfirm },
        bubbles: true,
        composed: true,
      })
    );
  };

  private onConfirmTurnOn = (): void => {
    this.dispatchEvent(
      new CustomEvent<{ enabled: boolean }>('app-panel-autoconfirm-change', {
        detail: { enabled: false },
        bubbles: true,
        composed: true,
      })
    );
  };

  private onModifyToggle = (): void => {
    this.dispatchEvent(
      new CustomEvent(this.modifyComposerOpen ? 'app-modify-close' : 'app-modify-open', {
        bubbles: true,
        composed: true,
      })
    );
  };

  private onModifyCancel = (): void => {
    this.modifyDraft = '';
    this.dispatchEvent(new CustomEvent('app-modify-close', { bubbles: true, composed: true }));
  };

  private onModifySubmit = (e: Event): void => {
    e.preventDefault();
    const instructions = this.modifyDraft.trim();
    if (!instructions || this.modifySubmitting) return;
    this.dispatchEvent(
      new CustomEvent<{ instructions: string }>('app-modify-submit', {
        detail: { instructions },
        bubbles: true,
        composed: true,
      })
    );
  };

  private onReloadModeToggle = (): void => {
    this.dispatchEvent(new CustomEvent('app-live-toggle', { bubbles: true, composed: true }));
  };

  private onReloadNowClick = (): void => {
    this.dispatchEvent(new CustomEvent('app-live-reload', { bubbles: true, composed: true }));
  };

  private computeLiveAnnouncement(): string {
    if (this.statusError) {
      return this.statusError;
    }
    if (this.activeRequest) {
      const label = this.actionLabel(this.activeRequest.action);
      if (this.activeRequest.state === 'completed') {
        return `Answer ready for ${label} from ${this.ownerDisplayName || 'owning agent'}.`;
      }
      if (
        this.activeRequest.state === 'failed' ||
        this.activeRequest.state === 'expired' ||
        this.activeRequest.state === 'canceled'
      ) {
        return `${label}: ${safeAppErrorMessage(this.activeRequest.error || this.activeRequest.state)}`;
      }
      if (this.polling) {
        return `Waiting for ${this.ownerDisplayName || 'owning agent'} to answer ${label}.`;
      }
    }
    if (this.bridgeTimedOut || this.diagnostic === 'helper_timeout') {
      return 'Interactive actions are unavailable for this bundle. Ordinary viewing and authorized HTML review remain available.';
    }
    if (this.diagnostic === 'app_channel_unsupported') {
      return 'Interactive actions are disabled because the bundle helper did not enable the app channel.';
    }
    if (!this.isCurrentVersion) {
      return `Viewing older version v${this.viewedSeq}. New actions are disabled; previous answers remain available in History.`;
    }
    if (!this.autoConfirm && this.autoConfirmPausedReason) {
      return this.autoConfirmPausedReason;
    }
    if (this.ownerResuming) {
      return `Resuming ${this.ownerDisplayName || 'the owning agent'}…`;
    }
    if (this.ownerWaking) {
      return `Waking ${this.ownerDisplayName || 'the owning agent'}…`;
    }
    if (this.ownerAvailability === 'suspended') {
      return `${this.ownerDisplayName || 'The owning agent'} is suspended. Actions cannot run until it is resumed.`;
    }
    if (this.ownerAvailability === 'unavailable') {
      return `${this.ownerDisplayName || 'The owning agent'} is currently unavailable. Actions cannot run until it is running.`;
    }
    return '';
  }

  override render() {
    const showTimeoutDiagnostic = this.bridgeTimedOut || this.diagnostic === 'helper_timeout';
    const showUnsupportedDiagnostic =
      !showTimeoutDiagnostic && this.diagnostic === 'app_channel_unsupported';
    const showStatusRetry =
      Boolean(this.activeRequest) &&
      !isTerminalAppRequestState(this.activeRequest!.state) &&
      !this.polling;
    const showOwnerUnavailable =
      this.isCurrentVersion &&
      (this.ownerResuming ||
        this.ownerWaking ||
        this.ownerAvailability === 'suspended' ||
        this.ownerAvailability === 'unavailable');
    const liveBusy = this.liveChecking || this.ownerResuming || this.ownerWaking;
    const liveAnnouncement = this.computeLiveAnnouncement();

    return html`
      <section class="app-panel" aria-label="Scion app panel">
        <div
          class="sr-only"
          role="status"
          aria-live="polite"
          aria-atomic="true"
          data-app-live-status
        >
          ${liveAnnouncement}
        </div>
        <div class="panel-header">
          <div class="panel-title-group">
            <div class="panel-title">
              <sl-icon name="sliders"></sl-icon>
              <span>Scion app panel</span>
              ${this.ownerDisplayName
                ? html`<sl-badge variant="neutral" pill>${this.ownerDisplayName}</sl-badge>`
                : nothing}
            </div>
            <div class="panel-subtitle" data-app-panel-subtitle>
              ${this.ownerDisplayName
                ? `Requests sent to ${this.ownerDisplayName} · Scion host controls`
                : 'Scion host controls'}
            </div>
          </div>
          <div class="panel-actions">
            ${this.canModify && this.appEnabled && this.isCurrentVersion
              ? html`
                  <button
                    type="button"
                    class="panel-btn"
                    aria-expanded=${this.modifyComposerOpen ? 'true' : 'false'}
                    data-testid="app-edit-toggle"
                    @click=${this.onModifyToggle}
                  >
                    <sl-icon name="pencil-square"></sl-icon>
                    <span>${this.modifyComposerOpen ? 'Close editor' : 'Edit app…'}</span>
                  </button>
                `
              : nothing}
            ${this.appEnabled && this.isCurrentVersion
              ? html`
                  <button
                    type="button"
                    class="panel-btn ${this.autoConfirm ? 'autoconfirm-on' : ''}"
                    aria-pressed=${this.autoConfirm ? 'false' : 'true'}
                    title=${this.autoConfirm
                      ? 'Confirmation is off; actions run without asking. Click to turn confirmation on.'
                      : 'Scion asks before running actions. Click to turn confirmation off.'}
                    data-app-autoconfirm-toggle
                    @click=${this.onAutoConfirmToggle}
                  >
                    <sl-icon
                      name=${this.autoConfirm ? 'shield-exclamation' : 'shield-check'}
                    ></sl-icon>
                    <span>${this.autoConfirm ? 'Confirm: Off' : 'Confirm: On'}</span>
                  </button>
                `
              : nothing}
            <button
              type="button"
              class="panel-btn"
              aria-expanded=${this.historyOpen ? 'true' : 'false'}
              aria-controls="app-history-section"
              data-app-history-toggle
              @click=${(): void => void this.toggleHistory()}
            >
              <sl-icon name="clock-history"></sl-icon>
              <span>${this.historyOpen ? 'Hide history' : `History (v${this.viewedSeq})`}</span>
            </button>
            <button
              type="button"
              class="panel-btn"
              aria-label="Close interactive app panel"
              data-app-panel-close
              @click=${this.onCloseClick}
            >
              <sl-icon name="x-lg"></sl-icon>
              <span>Close</span>
            </button>
          </div>
        </div>

        ${this.availableSeq > this.viewedSeq && this.viewedSeq > 0
          ? html`
              <div
                class="notice-bar reload-banner"
                role="status"
                aria-live="polite"
                data-testid="app-reload-banner"
              >
                <span class="notice-bar-content">
                  <sl-icon name="arrow-clockwise"></sl-icon>
                  <span>
                    ${this.liveRefreshActive && this.deferredReload
                      ? `v${this.availableSeq} is ready — will auto-reload when idle.`
                      : `v${this.availableSeq} is ready.`}
                  </span>
                </span>
                <span class="reload-banner-actions">
                  ${this.liveRefreshEnabled
                    ? html`
                        <button
                          type="button"
                          class="panel-btn"
                          aria-pressed=${this.liveRefreshActive ? 'true' : 'false'}
                          ?disabled=${liveBusy}
                          data-testid="app-reload-mode-toggle"
                          @click=${this.onReloadModeToggle}
                        >
                          <span>
                            ${this.ownerResuming
                              ? 'Resuming…'
                              : this.ownerWaking
                                ? 'Waking…'
                                : this.liveChecking
                                  ? 'Checking…'
                                  : this.liveRefreshActive
                                    ? 'Auto-reload on idle'
                                    : 'Manual'}
                          </span>
                        </button>
                      `
                    : nothing}
                  <button
                    type="button"
                    class="panel-btn primary"
                    data-testid="app-reload-now"
                    ?disabled=${this.refreshing}
                    @click=${this.onReloadNowClick}
                  >
                    <sl-icon name="arrow-clockwise"></sl-icon>
                    <span>Reload now</span>
                  </button>
                </span>
              </div>
            `
          : nothing}
        ${this.modifyComposerOpen && this.canModify && this.appEnabled && this.isCurrentVersion
          ? html`
              <form
                class="modify-composer"
                data-testid="app-modify-composer"
                @submit=${this.onModifySubmit}
              >
                <label class="modify-composer-label" for="scion-app-modify-input">
                  Request an app update from ${this.ownerDisplayName || 'the owning agent'}
                </label>
                <div class="modify-composer-hint">
                  Describe the change you want. The agent will publish a new version
                  (v${this.viewedSeq + 1}) without overwriting v${this.viewedSeq}.
                </div>
                <textarea
                  id="scion-app-modify-input"
                  class="modify-textarea"
                  maxlength=${MAX_APP_STRING_LENGTH}
                  placeholder="e.g., Add country flag emojis next to each city"
                  .value=${this.modifyDraft}
                  ?disabled=${this.modifySubmitting}
                  data-testid="app-modify-input"
                  @input=${(e: Event): void => {
                    this.modifyDraft = (e.target as HTMLTextAreaElement).value;
                  }}
                ></textarea>
                ${this.modifyError
                  ? html`
                      <div class="notice-bar warning" role="alert" data-testid="app-modify-error">
                        <span class="notice-bar-content">
                          <sl-icon name="exclamation-triangle"></sl-icon>
                          <span>${this.modifyError}</span>
                        </span>
                      </div>
                    `
                  : nothing}
                <div class="modify-composer-footer">
                  <span class="modify-composer-hint">
                    ${Array.from(this.modifyDraft).length} / ${MAX_APP_STRING_LENGTH}
                  </span>
                  <span class="modify-composer-actions">
                    <button
                      type="button"
                      class="panel-btn"
                      data-testid="app-modify-cancel"
                      ?disabled=${this.modifySubmitting}
                      @click=${this.onModifyCancel}
                    >
                      <span>Cancel</span>
                    </button>
                    <button
                      type="submit"
                      class="panel-btn primary"
                      data-testid="app-modify-submit"
                      ?disabled=${this.modifySubmitting || !this.modifyDraft.trim()}
                    >
                      <sl-icon name="send"></sl-icon>
                      <span>${this.modifySubmitting ? 'Sending…' : 'Send edit request'}</span>
                    </button>
                  </span>
                </div>
              </form>
            `
          : nothing}
        ${this.autoConfirm && this.appEnabled && this.isCurrentVersion
          ? html`
              <div class="notice-bar warning" role="status" data-app-autoconfirm-notice>
                <span class="notice-bar-content">
                  <sl-icon name="exclamation-triangle"></sl-icon>
                  <span>
                    ${this.actions.some((a) => resolveActionConfirmation(a) === 'always')
                      ? `Confirm: Off for v${this.viewedSeq}. Standard actions are sent to ${this.ownerDisplayName || 'owning agent'} without asking; actions marked always-confirm still ask.`
                      : `Confirm: Off for v${this.viewedSeq}. Actions from this app are sent to ${this.ownerDisplayName || 'owning agent'} without asking.`}
                  </span>
                </span>
                <button
                  type="button"
                  class="panel-btn"
                  aria-label="Turn confirmation on"
                  data-app-confirm-turn-on
                  @click=${this.onConfirmTurnOn}
                >
                  <span>Turn on</span>
                </button>
              </div>
            `
          : nothing}
        ${!this.autoConfirm && this.autoConfirmPausedReason
          ? html`
              <div class="notice-bar warning" role="status" data-app-autoconfirm-paused>
                <span class="notice-bar-content">
                  <sl-icon name="exclamation-triangle"></sl-icon>
                  <span>${this.autoConfirmPausedReason}</span>
                </span>
              </div>
            `
          : nothing}
        ${showTimeoutDiagnostic
          ? html`
              <div
                class="notice-bar"
                role="status"
                aria-live="polite"
                data-app-timeout-notice
                data-app-diagnostic="helper_timeout"
              >
                <span class="notice-bar-content">
                  <sl-icon name="info-circle"></sl-icon>
                  <span>
                    Interactive actions are unavailable because this bundle did not acknowledge
                    <code>scion.app.v1</code> within 5 seconds (it may use an older review-only
                    helper instead of <code>scion-app-helper.js</code>). Ordinary viewing and
                    authorized HTML review remain available.
                  </span>
                </span>
              </div>
            `
          : nothing}
        ${showUnsupportedDiagnostic
          ? html`
              <div
                class="notice-bar"
                role="status"
                aria-live="polite"
                data-app-diagnostic="app_channel_unsupported"
              >
                <span class="notice-bar-content">
                  <sl-icon name="info-circle"></sl-icon>
                  <span>
                    Interactive actions are disabled because this bundle helper did not enable the
                    app channel. Ordinary viewing and authorized HTML review remain available.
                  </span>
                </span>
              </div>
            `
          : nothing}
        ${!this.isCurrentVersion
          ? html`
              <div class="notice-bar" data-app-old-version-notice>
                <span class="notice-bar-content">
                  <sl-icon name="shield-lock"></sl-icon>
                  <span>
                    Viewing an older version (v${this.viewedSeq}). New actions are disabled here;
                    you can still reopen your previous answers in History.
                  </span>
                </span>
              </div>
            `
          : nothing}
        ${showOwnerUnavailable
          ? html`
              <div
                class="notice-bar warning"
                role="status"
                data-app-owner-unavailable
                data-owner-availability=${this.ownerAvailability}
              >
                <span class="notice-bar-content">
                  <sl-icon
                    name=${this.ownerResuming || this.ownerWaking
                      ? 'arrow-repeat'
                      : 'exclamation-triangle'}
                  ></sl-icon>
                  <span>
                    ${this.ownerResuming
                      ? `Resuming ${this.ownerDisplayName || 'the owning agent'}…`
                      : this.ownerWaking
                        ? `Waking ${this.ownerDisplayName || 'the owning agent'}…`
                        : this.ownerAvailability === 'suspended'
                          ? `${this.ownerDisplayName || 'The owning agent'} is suspended. Actions cannot run until it is resumed.`
                          : `${this.ownerDisplayName || 'The owning agent'} is currently unavailable. Actions cannot run until it is running.`}
                  </span>
                </span>
              </div>
            `
          : nothing}
        ${this.bindingExpired
          ? html`
              <div class="notice-bar warning" role="status" data-app-binding-expired>
                <span class="notice-bar-content">
                  <sl-icon name="exclamation-triangle"></sl-icon>
                  <span>
                    ${this.sessionRecoveryError ||
                    'App session expired — no action was sent. Reconnect to refresh saved state before trying again.'}
                  </span>
                </span>
                <button
                  type="button"
                  class="panel-btn"
                  data-app-refresh-session
                  ?disabled=${this.sessionRecovering}
                  @click=${this.onRefreshSessionClick}
                >
                  <sl-icon name="arrow-clockwise"></sl-icon>
                  <span>${this.sessionRecovering ? 'Reconnecting…' : 'Reconnect'}</span>
                </button>
              </div>
            `
          : nothing}
        ${this.statusError
          ? html`
              <div class="notice-bar warning" role="alert" data-app-status-error>
                <span class="notice-bar-content">
                  <sl-icon name="exclamation-triangle"></sl-icon>
                  <span>${this.statusError}</span>
                </span>
                ${showStatusRetry
                  ? html`
                      <button
                        type="button"
                        class="panel-btn"
                        data-app-retry-btn
                        @click=${this.onRetryClick}
                      >
                        <sl-icon name="arrow-clockwise"></sl-icon>
                        <span>Retry</span>
                      </button>
                    `
                  : nothing}
              </div>
            `
          : nothing}
        <div
          role="region"
          aria-label="Active app request"
          aria-live="polite"
          data-app-status-region
        >
          ${this.activeRequest ? this.renderRequestCard(this.activeRequest, false) : nothing}
        </div>
        ${matchZeroInputStatusAction(this.actions)
          ? html`
              <scion-web-status-check-adapter
                .artifactId=${this.artifactId}
                .viewedSeq=${this.viewedSeq}
                .isCurrentVersion=${this.isCurrentVersion}
                .ownerDisplayName=${this.ownerDisplayName}
                .ownerAvailability=${this.ownerAvailability}
                .actions=${this.actions}
                .appEnabled=${this.appEnabled}
              ></scion-web-status-check-adapter>
            `
          : nothing}
        ${this.historyOpen
          ? html`
              <div
                id="app-history-section"
                class="history-section"
                role="region"
                aria-label="Private request history for v${this.viewedSeq}"
                data-app-history-list
              >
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
