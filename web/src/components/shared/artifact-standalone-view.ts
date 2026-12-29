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
 * Full-screen in-app artifact viewer for installed PWA / standalone mode
 * (ptone/scion#11723).
 *
 * In `display-mode: standalone` (or iOS `navigator.standalone`), opening a
 * `target="_blank"` artifact view or raw file link navigates the same
 * chrome-less window with no browser Back button or tab switcher. This
 * component renders HTML bundle views (in the shared sandboxed untrusted
 * frame) and inline raw files (images and text) in-app with a fixed
 * "Back to Scion" bar so the user can always return.
 */

import { LitElement, html, css, nothing } from 'lit';
import type { PropertyValues, TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch } from '../../client/api.js';
import { ARTIFACTS_APPS_FLAG, isFeatureEnabled } from '../../utils/feature-flags.js';
import {
  describeCompactAppFeedback,
  loadArtifactAppModule,
  type AppLiveReadinessPhase,
  type ArtifactAppController,
  type ArtifactAppStateSnapshot,
} from '../artifact-app/app-loader.js';
import type { AppLoadResponse } from '../../client/artifacts-app.js';
import type { HTMLReviewThemeChoice } from '../artifact-review/html-review-bridge.js';
import type { ArtifactPreviewOpenDetail } from '../../client/artifact-preview.js';
import {
  HtmlLinkBridge,
  renderUntrustedViewFrame,
  untrustedViewFrameStyles,
} from './untrusted-view-frame.js';

export interface StandaloneArtifactAppContext {
  artifactId: string;
  seq: number;
  isCurrentVersion: boolean;
  allowedFiles: string[];
  viewerId?: string | undefined;
  themeChoice?: HTMLReviewThemeChoice | undefined;
  previousSeq?: number | undefined;
  autoConfirmResetReason?: string | undefined;
}

export type StandaloneArtifactViewTarget =
  | {
      kind: 'html';
      title: string;
      path: string;
      url: string;
      owner: string;
      /** Artifact ID and version seq for identity verification on Review handoff. */
      artifactId?: string | undefined;
      seq?: number | undefined;
      /** Interactive app context when viewing an app bundle with ARTIFACTS_APPS_FLAG enabled. */
      app?: StandaloneArtifactAppContext | undefined;
    }
  | {
      kind: 'raw';
      title: string;
      path: string;
      /** Raw file URL (e.g. /api/v1/artifacts/{id}/versions/{seq}/files/{path}). */
      rawUrl: string;
      /** Streaming URL for fetch() of text content (same URL with ?stream=1). */
      streamUrl: string;
      /** Media type (e.g. 'image/png', 'text/markdown', 'text/plain'). */
      mediaType: string;
    };

@customElement('scion-artifact-standalone-view')
export class ScionArtifactStandaloneView extends LitElement {
  @property({ attribute: false }) target: StandaloneArtifactViewTarget | null = null;
  @property({ type: Boolean }) reviewEnabled = false;
  @property({ type: Boolean }) reviewActive = false;
  @property({ type: Boolean }) liveRefreshEnabled = false;
  @property({ type: Boolean }) liveRefreshActive = false;
  @property({ type: Boolean }) liveBusy = false;
  @property({ type: String }) liveReadinessPhase: AppLiveReadinessPhase = 'idle';
  @property({ type: Number }) availableSeq = 0;
  @property({ type: Boolean }) deferredReload = false;
  @property({ type: Boolean }) refreshing = false;

  @state() private loading = false;
  @state() private rawText: string | null = null;
  @state() private loadError: string | null = null;
  @state() private appState: ArtifactAppStateSnapshot | null = null;

  get currentAppState(): ArtifactAppStateSnapshot | null {
    return this.appState;
  }

  syncAppLoadResponse(res: AppLoadResponse): void {
    this.appController?.syncLoadResponse(res);
  }

  private abortController: AbortController | null = null;
  private loadGen = 0;
  private appController: ArtifactAppController | null = null;
  private appMountGen = 0;

  private htmlLinkBridge = new HtmlLinkBridge({
    getIframe: () =>
      this.target?.kind === 'html'
        ? (this.shadowRoot?.querySelector('.untrusted iframe') as HTMLIFrameElement | null)
        : null,
    isPreviewOpen: () => false,
    onOpenAttachment: (id) => {
      this.dispatchEvent(
        new CustomEvent<ArtifactPreviewOpenDetail>('artifact-open-preview', {
          detail: { kind: 'attachment', id },
          bubbles: true,
          composed: true,
        })
      );
    },
  });

  static override styles = [
    untrustedViewFrameStyles,
    css`
      :host {
        display: block;
      }

      .standalone-shell {
        position: fixed;
        inset: 0;
        z-index: 1000;
        display: flex;
        flex-direction: column;
        height: var(--scion-app-height, 100dvh);
        overflow: hidden;
        background: var(--scion-bg, var(--sl-color-neutral-50));
        color: var(--scion-text, var(--sl-color-neutral-900));
      }

      .standalone-bar {
        position: relative;
        z-index: 2;
        flex-shrink: 0;
        display: flex;
        align-items: center;
        flex-wrap: wrap;
        gap: 0.45rem 0.75rem;
        padding: max(0.5rem, env(safe-area-inset-top)) max(0.75rem, env(safe-area-inset-right))
          0.5rem max(0.75rem, env(safe-area-inset-left));
        background: var(--scion-surface, var(--sl-color-neutral-0));
        border-bottom: 1px solid var(--scion-border, var(--sl-color-neutral-200));
      }

      .back-to-scion-btn,
      .standalone-review-btn {
        flex-shrink: 0;
      }

      .standalone-title {
        flex: 1;
        min-width: 0;
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
        font-size: 0.875rem;
        font-weight: 500;
        color: var(--scion-text-muted, var(--sl-color-neutral-600));
      }

      @media (max-width: 640px) {
        .standalone-title {
          position: absolute;
          width: 1px;
          height: 1px;
          padding: 0;
          margin: -1px;
          overflow: hidden;
          clip: rect(0 0 0 0);
          clip-path: inset(50%);
          white-space: nowrap;
          border: 0;
        }
      }

      .app-mode-toggle {
        flex-shrink: 0;
        display: inline-flex;
        align-items: center;
        gap: 0.3rem;
        font: inherit;
        font-size: 0.75rem;
        font-weight: 500;
        padding: 0.28rem 0.6rem;
        border-radius: var(--scion-radius-sm);
        border: 1px solid var(--scion-border);
        background: var(--scion-surface);
        color: var(--scion-text);
        cursor: pointer;
        line-height: 1.25;
      }

      .app-mode-toggle:hover {
        border-color: var(--scion-border-hover);
        background: var(--scion-action-hover-primary-bg);
      }

      .app-mode-toggle:focus-visible {
        outline: 2px solid var(--scion-primary);
        outline-offset: 2px;
      }

      .app-mode-toggle.mode-unavailable {
        border-color: var(--scion-border);
        color: var(--scion-text-muted);
      }

      .app-mode-toggle[aria-expanded='true'] {
        border-color: var(--scion-primary);
        background: var(--scion-primary);
        color: var(--scion-primary-text);
      }

      .app-mode-toggle[aria-expanded='true']:hover {
        border-color: var(--scion-primary-hover);
        background: var(--scion-primary-hover);
      }

      .app-toolbar-controls {
        display: inline-flex;
        align-items: center;
        flex-wrap: wrap;
        gap: 0.35rem;
        min-width: 0;
        max-width: 100%;
      }

      .app-confirm-off-btn {
        flex-shrink: 0;
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
        font: inherit;
        font-size: 0.75rem;
        font-weight: 600;
        padding: 0.28rem 0.5rem;
        border-radius: var(--scion-radius-sm);
        border: 1px solid var(--scion-warning-border);
        background: var(--scion-warning-bg);
        color: var(--scion-warning-text);
        cursor: pointer;
        line-height: 1.25;
        white-space: nowrap;
      }

      .app-confirm-off-btn:hover {
        background: var(--scion-action-hover-warning-bg);
        border-color: var(--scion-warning-border);
      }

      .app-confirm-off-btn:focus-visible {
        outline: 2px solid var(--scion-primary);
        outline-offset: 2px;
      }

      .app-reconnect-btn {
        flex-shrink: 0;
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
        font: inherit;
        font-size: 0.75rem;
        font-weight: 600;
        padding: 0.28rem 0.5rem;
        border-radius: var(--scion-radius-sm);
        border: 1px solid var(--scion-warning-border);
        background: var(--scion-warning-bg);
        color: var(--scion-warning-text);
        cursor: pointer;
        line-height: 1.25;
        white-space: nowrap;
      }

      .app-reconnect-btn:hover {
        background: var(--scion-action-hover-warning-bg);
        border-color: var(--scion-warning-border);
      }

      .app-reconnect-btn:focus-visible {
        outline: 2px solid var(--scion-primary);
        outline-offset: 2px;
      }

      .app-reconnect-btn:disabled {
        opacity: 0.6;
        cursor: not-allowed;
      }

      .app-compact-status {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
        min-width: 0;
        max-width: min(14rem, 100%);
        padding: 0.2rem 0.5rem;
        border-radius: var(--scion-radius-full);
        border: 1px solid var(--scion-border);
        background: var(--scion-surface);
        color: var(--scion-text-muted);
        font-size: 0.75rem;
        font-weight: 500;
        line-height: 1.25;
      }

      .app-compact-status > sl-icon {
        flex-shrink: 0;
      }

      .app-compact-status-text {
        min-width: 0;
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
      }

      .app-compact-status.progress {
        border-color: var(--scion-primary);
        background: var(--scion-primary-tint);
        color: var(--scion-primary);
      }

      .app-compact-status.success {
        border-color: var(--scion-success-border);
        background: var(--scion-success-bg);
        color: var(--scion-success-text);
      }

      .app-compact-status.error {
        border-color: var(--scion-warning-border);
        background: var(--scion-warning-bg);
        color: var(--scion-warning-text);
      }

      .live-toggle,
      .live-available-btn {
        flex-shrink: 0;
        display: inline-flex;
        align-items: center;
        gap: 0.3rem;
        font: inherit;
        font-size: 0.75rem;
        font-weight: 500;
        padding: 0.28rem 0.6rem;
        border-radius: var(--scion-radius-sm);
        border: 1px solid var(--scion-border);
        background: var(--scion-surface);
        color: var(--scion-text);
        cursor: pointer;
        line-height: 1.25;
      }

      .live-toggle[aria-pressed='true'] {
        border-color: var(--scion-status-success);
        color: var(--scion-success-text);
        background: var(--scion-success-bg);
      }

      .live-toggle:focus-visible,
      .live-available-btn:focus-visible {
        outline: 2px solid var(--scion-primary);
        outline-offset: 2px;
      }

      .live-dot {
        width: 0.45rem;
        height: 0.45rem;
        border-radius: 50%;
        background: var(--scion-text-muted);
        flex-shrink: 0;
      }

      .live-toggle[aria-pressed='true'] .live-dot {
        background: var(--scion-status-success);
      }

      .live-available-btn {
        border-color: var(--scion-primary);
        color: var(--scion-primary);
        background: var(--scion-primary-tint);
      }

      .live-available-btn:disabled {
        opacity: 0.6;
        cursor: not-allowed;
      }

      .standalone-app-panel {
        flex-shrink: 0;
        max-height: 45%;
        overflow: auto;
        padding: 0 max(0.75rem, env(safe-area-inset-right))
          max(0.75rem, env(safe-area-inset-bottom)) max(0.75rem, env(safe-area-inset-left));
        background: var(--scion-bg);
        border-top: 1px solid var(--scion-border);
      }

      .standalone-body {
        flex: 1;
        min-height: 0;
        overflow: auto;
        display: flex;
        flex-direction: column;
        padding-bottom: env(safe-area-inset-bottom);
      }

      .standalone-body .untrusted {
        flex: 1;
        min-height: 0;
        border: none;
        border-radius: 0;
        --untrusted-frame-height: 100%;
      }

      .standalone-body .untrusted-frame-wrap {
        flex: 1;
        min-height: 0;
        display: flex;
        flex-direction: column;
      }

      .standalone-body .untrusted iframe {
        flex: 1;
        height: 100%;
      }

      .raw-image-wrap {
        flex: 1;
        display: flex;
        align-items: center;
        justify-content: center;
        padding: 1rem;
        overflow: auto;
      }

      .raw-image-wrap img {
        max-width: 100%;
        height: auto;
        display: block;
      }

      .raw-text {
        margin: 0;
        padding: 1rem max(1rem, env(safe-area-inset-right)) max(1rem, env(safe-area-inset-bottom))
          max(1rem, env(safe-area-inset-left));
        font-family: var(--scion-font-mono, monospace);
        font-size: 0.875rem;
        line-height: 1.5;
        white-space: pre-wrap;
        word-break: break-word;
        color: var(--scion-text, var(--sl-color-neutral-900));
      }

      .state-box {
        flex: 1;
        display: flex;
        flex-direction: column;
        align-items: center;
        justify-content: center;
        gap: 0.75rem;
        padding: 2rem 1rem;
        color: var(--scion-text-muted, var(--sl-color-neutral-600));
        text-align: center;
      }

      .state-box p {
        margin: 0;
      }
    `,
  ];

  private onKeyDown = (e: KeyboardEvent): void => {
    if (!this.target) return;
    if (e.key === 'Escape') {
      if (this.appState?.pendingProposal) return;
      e.preventDefault();
      this.close();
      return;
    }
    if (e.key === 'Tab' && !this.appState?.pendingProposal) {
      const root = this.shadowRoot;
      if (!root || !root.activeElement) return;
      const focusables = root.querySelectorAll(
        'button:not([disabled]), sl-button:not([disabled]), sl-icon-button:not([disabled]), a[href], iframe, scion-app-panel'
      );
      if (focusables.length === 1) {
        e.preventDefault();
      }
    }
  };

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener('keydown', this.onKeyDown);
    this.htmlLinkBridge.attach();
  }

  override disconnectedCallback(): void {
    window.removeEventListener('keydown', this.onKeyDown);
    this.htmlLinkBridge.detach();
    this.abortController?.abort();
    this.abortController = null;
    this.teardownArtifactApp('unmount');
    super.disconnectedCallback();
  }

  protected override willUpdate(changed: PropertyValues): void {
    if (changed.has('target')) {
      this.syncTarget();
    }
  }

  private syncTarget(): void {
    this.htmlLinkBridge.reset();
    this.abortController?.abort();
    this.abortController = null;
    this.loadGen++;
    this.loading = false;
    this.rawText = null;
    this.loadError = null;
    this.teardownArtifactApp('target_change');

    const t = this.target;
    if (!t || t.kind !== 'raw') return;
    if (t.mediaType.toLowerCase().startsWith('image/')) return;
    void this.fetchRawText(t.streamUrl);
  }

  private onHtmlFrameLoad = (e: Event): void => {
    const iframe = e.target as HTMLIFrameElement | null;
    if (!iframe) return;
    const t = this.target;
    if (t?.kind === 'html' && t.app && isFeatureEnabled(ARTIFACTS_APPS_FLAG)) {
      void this.mountArtifactApp(iframe, t.app);
      return;
    }
    this.teardownArtifactApp('non_app_frame');
  };

  private async mountArtifactApp(
    iframe: HTMLIFrameElement,
    app: StandaloneArtifactAppContext
  ): Promise<void> {
    const gen = ++this.appMountGen;
    if (!app.artifactId) return;
    const loaded = await loadArtifactAppModule();
    if (gen !== this.appMountGen || !this.isConnected) return;
    const t = this.target;
    if (
      t?.kind !== 'html' ||
      !t.app ||
      t.app.artifactId !== app.artifactId ||
      t.app.seq !== app.seq
    ) {
      return;
    }
    if (!this.appController) {
      this.appController = loaded.createController((snap) => {
        this.appState = snap;
        this.emitAppStateChange(snap);
      });
    }
    await this.appController.mount(iframe, {
      artifactId: app.artifactId,
      seq: app.seq,
      isCurrentVersion: app.isCurrentVersion,
      viewerId: app.viewerId ?? '',
      allowedFiles: app.allowedFiles,
      themeChoice: app.themeChoice,
      reviewBridge: null,
      reviewEnabled: false,
      ...(app.previousSeq ? { previousSeq: app.previousSeq } : {}),
      ...(app.autoConfirmResetReason ? { autoConfirmResetReason: app.autoConfirmResetReason } : {}),
    });
  }

  private teardownArtifactApp(reason: string): void {
    this.appMountGen++;
    if (this.appController) {
      this.appController.invalidate(reason);
    }
    if (this.appState !== null) {
      this.appState = null;
      this.emitAppStateChange(null);
    }
  }

  private emitAppStateChange(state: ArtifactAppStateSnapshot | null): void {
    this.dispatchEvent(
      new CustomEvent<{ state: ArtifactAppStateSnapshot | null }>('standalone-app-state-change', {
        detail: { state },
        bubbles: true,
        composed: true,
      })
    );
  }

  private onLiveToggle = (): void => {
    this.dispatchEvent(new CustomEvent('live-toggle', { bubbles: true, composed: true }));
  };

  private onLiveReload = (): void => {
    this.dispatchEvent(new CustomEvent('live-reload', { bubbles: true, composed: true }));
  };

  private renderLiveControls(): TemplateResult | typeof nothing {
    if (!this.liveRefreshEnabled && this.availableSeq <= 0) return nothing;
    return html`
      ${this.liveRefreshEnabled
        ? html`<button
            type="button"
            class="live-toggle"
            aria-pressed=${this.liveRefreshActive ? 'true' : 'false'}
            ?disabled=${this.liveBusy}
            data-testid="standalone-live-toggle"
            @click=${this.onLiveToggle}
          >
            <span class="live-dot" aria-hidden="true"></span>
            Live
          </button>`
        : nothing}
      ${this.availableSeq > 0
        ? html`<button
            type="button"
            class="live-available-btn"
            data-testid="standalone-live-available"
            ?disabled=${this.refreshing}
            @click=${this.onLiveReload}
          >
            ${this.deferredReload
              ? `v${this.availableSeq} queued`
              : `v${this.availableSeq} available`}
          </button>`
        : nothing}
    `;
  }

  private getAppFocusReturnTarget(): HTMLElement | null {
    return (
      (this.shadowRoot?.querySelector('.app-mode-toggle') as HTMLElement | null) ??
      (this.shadowRoot?.querySelector('.back-to-scion-btn') as HTMLElement | null)
    );
  }

  private onToggleAppPanel = (): void => {
    if (!this.appController || !this.appState) return;
    if (this.appState.panelOpen) {
      this.appController.closePanel();
    } else {
      this.appController.openPanel();
      void this.updateComplete.then(async () => {
        const panel = this.shadowRoot?.querySelector('scion-app-panel') as
          | (HTMLElement & { updateComplete?: Promise<unknown> })
          | null;
        if (!panel) return;
        if (panel.updateComplete) {
          await panel.updateComplete;
        }
        if (panel.isConnected && typeof panel.scrollIntoView === 'function') {
          panel.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
        }
      });
    }
  };

  private onAppPanelClose = (): void => {
    this.appController?.closePanel();
    void this.updateComplete.then(() => {
      this.getAppFocusReturnTarget()?.focus();
    });
  };

  private renderAppModeControl(seq: number): TemplateResult | typeof nothing {
    const app = this.appState;
    if (!app || (!app.appVersionDetected && !app.bridgeTimedOut && !app.diagnostic)) {
      return nothing;
    }
    let modeState = 'use';
    let modeClass = 'mode-use';
    let label = 'App panel';
    if (app.bridgeTimedOut || app.diagnostic) {
      modeState = 'unavailable';
      modeClass = 'mode-unavailable';
      label = 'App panel · Unavailable';
    } else if (!app.isCurrentVersion) {
      modeState = 'history-only';
      modeClass = 'mode-unavailable';
      label = `App panel · History (v${seq})`;
    } else if (!app.appEnabled) {
      modeState = 'unavailable';
      modeClass = 'mode-unavailable';
      label = 'App panel';
    }
    const title = app.panelOpen ? 'Hide Scion app panel' : 'Show Scion app panel';
    const compactFeedback = describeCompactAppFeedback(app, this.liveReadinessPhase);
    return html`<span class="app-toolbar-controls" data-app-toolbar-controls>
      <button
        type="button"
        class="app-mode-toggle ${modeClass}"
        aria-expanded=${app.panelOpen ? 'true' : 'false'}
        title=${title}
        data-app-mode-indicator=${modeState}
        @click=${this.onToggleAppPanel}
      >
        <sl-icon name="sliders"></sl-icon>
        <span>${label}</span>
        <sl-icon name=${app.panelOpen ? 'chevron-up' : 'chevron-down'}></sl-icon>
      </button>
      ${app.autoConfirm && app.appEnabled && app.isCurrentVersion
        ? html`<button
            type="button"
            class="app-confirm-off-btn"
            title="Confirmation is off. Click to turn confirmation on."
            aria-label="Confirm: Off — turn confirmation on"
            data-app-toolbar-confirm-off
            @click=${this.onRestoreConfirmOn}
          >
            <sl-icon name="shield-exclamation"></sl-icon>
            <span>Confirm: Off</span>
          </button>`
        : nothing}
      ${compactFeedback
        ? html`<span
            class="app-compact-status ${compactFeedback.variant}"
            role=${compactFeedback.variant === 'error' ? 'alert' : 'status'}
            aria-live="polite"
            title=${compactFeedback.detail}
            data-app-compact-status
            data-status-kind=${compactFeedback.variant}
          >
            <sl-icon name=${compactFeedback.icon}></sl-icon>
            <span class="app-compact-status-text">${compactFeedback.label}</span>
          </span>`
        : nothing}
      ${compactFeedback?.actionKind === 'reconnect' && compactFeedback.actionLabel
        ? html`<button
            type="button"
            class="app-reconnect-btn"
            title=${compactFeedback.detail}
            aria-label=${`${compactFeedback.actionLabel} app session`}
            data-app-toolbar-reconnect
            ?disabled=${app.sessionRecovering}
            @click=${this.onReconnectAppSession}
          >
            <sl-icon name="arrow-clockwise"></sl-icon>
            <span>${compactFeedback.actionLabel}</span>
          </button>`
        : nothing}
    </span>`;
  }

  private onRestoreConfirmOn = (): void => {
    this.appController?.setAutoConfirm(false);
  };

  private onReconnectAppSession = (): void => {
    void this.appController?.refreshBinding();
  };

  private async fetchRawText(url: string): Promise<void> {
    const gen = ++this.loadGen;
    const ctrl = new AbortController();
    this.abortController = ctrl;
    this.loading = true;
    this.loadError = null;
    this.rawText = null;

    try {
      const resp = await apiFetch(url, { signal: ctrl.signal, authErrors: 'caller' });
      if (!resp.ok) {
        throw new Error(`Could not load file (${resp.status}).`);
      }
      const text = await resp.text();
      if (gen !== this.loadGen) return;
      this.rawText = text;
    } catch (err) {
      if (ctrl.signal.aborted || gen !== this.loadGen) return;
      this.loadError = err instanceof Error ? err.message : 'Could not load file.';
    } finally {
      if (gen === this.loadGen) {
        this.loading = false;
        this.abortController = null;
      }
    }
  }

  private close = (): void => {
    this.dispatchEvent(new CustomEvent('standalone-view-close', { bubbles: true, composed: true }));
  };

  private onReview = (): void => {
    const t = this.target;
    if (!t || t.kind !== 'html') return;
    this.dispatchEvent(
      new CustomEvent<{ artifactId?: string; seq?: number; path: string }>(
        'standalone-view-review',
        {
          detail: {
            ...(t.artifactId ? { artifactId: t.artifactId } : {}),
            ...(t.seq !== undefined ? { seq: t.seq } : {}),
            path: t.path,
          },
          bubbles: true,
          composed: true,
        }
      )
    );
  };

  private renderBody(target: StandaloneArtifactViewTarget): TemplateResult {
    if (target.kind === 'html') {
      return renderUntrustedViewFrame({
        url: target.url,
        title: target.title,
        owner: target.owner,
        onLoad: this.onHtmlFrameLoad,
      });
    }
    if (target.mediaType.toLowerCase().startsWith('image/')) {
      return html`
        <div class="raw-image-wrap">
          <img src=${target.rawUrl} alt=${target.title} />
        </div>
      `;
    }
    if (this.loading) {
      return html`
        <div class="state-box">
          <sl-spinner></sl-spinner>
          <p>Loading ${target.path}…</p>
        </div>
      `;
    }
    if (this.loadError) {
      return html`
        <div class="state-box">
          <sl-icon name="exclamation-triangle"></sl-icon>
          <p>${this.loadError}</p>
          <sl-button size="small" @click=${(): void => void this.fetchRawText(target.streamUrl)}>
            Retry
          </sl-button>
        </div>
      `;
    }
    return html`<pre class="raw-text"><code>${this.rawText ?? ''}</code></pre>`;
  }

  override render(): TemplateResult | typeof nothing {
    const t = this.target;
    if (!t) return nothing;
    return html`
      <div
        class="standalone-shell"
        role="dialog"
        aria-modal="true"
        aria-label=${t.title}
        data-testid="standalone-artifact-view"
      >
        <div class="standalone-bar">
          <sl-button
            size="small"
            class="back-to-scion-btn"
            data-testid="standalone-back-to-scion"
            @click=${this.close}
          >
            <sl-icon slot="prefix" name="arrow-left"></sl-icon>
            Back to Scion
          </sl-button>
          <span class="standalone-title" title=${t.path}>${t.path}</span>
          ${t.kind === 'html' && this.reviewEnabled
            ? html`<sl-button
                size="small"
                variant=${this.reviewActive ? 'primary' : 'default'}
                class="standalone-review-btn"
                data-testid="standalone-review-btn"
                @click=${this.onReview}
              >
                <sl-icon slot="prefix" name="chat-left-text"></sl-icon>
                Review
              </sl-button>`
            : nothing}
          ${this.renderLiveControls()}
          ${t.kind === 'html' && t.app ? this.renderAppModeControl(t.app.seq) : nothing}
        </div>
        <div class="standalone-body">${this.renderBody(t)}</div>
        ${t.kind === 'html' && t.app && this.appState?.panelOpen
          ? html`<div class="standalone-app-panel">
              <scion-app-panel
                .artifactId=${t.app.artifactId}
                .viewedSeq=${t.app.seq}
                .isCurrentVersion=${t.app.isCurrentVersion}
                .ownerDisplayName=${this.appState.ownerDisplayName}
                .ownerAvailability=${this.appState.ownerAvailability}
                .ownerWaking=${this.appState.ownerWaking || this.liveReadinessPhase === 'waking'}
                .liveChecking=${this.liveReadinessPhase === 'checking'}
                .ownerResuming=${this.liveReadinessPhase === 'resuming'}
                .actions=${this.appState.actions}
                .appEnabled=${this.appState.appEnabled}
                .bridgeReady=${this.appState.bridgeReady}
                .bridgeTimedOut=${this.appState.bridgeTimedOut}
                .appSupported=${this.appState.appSupported}
                .diagnostic=${this.appState.diagnostic}
                .bindingExpired=${this.appState.bindingExpired}
                .sessionRecovering=${this.appState.sessionRecovering}
                .sessionRecoveryError=${this.appState.sessionRecoveryError}
                .activeRequest=${this.appState.activeRequest}
                .polling=${this.appState.polling}
                .statusError=${this.appState.statusError}
                .stateDeclared=${this.appState.stateDeclared}
                .autoConfirm=${this.appState.autoConfirm}
                .autoConfirmPausedReason=${this.appState.autoConfirmPausedReason}
                .canModify=${this.appState.canModify}
                .modifyComposerOpen=${this.appState.modifyComposerOpen}
                .modifySubmitting=${this.appState.modifySubmitting}
                .modifyError=${this.appState.modifyError}
                .availableSeq=${this.availableSeq}
                .liveRefreshEnabled=${this.liveRefreshEnabled}
                .liveRefreshActive=${this.liveRefreshActive}
                .deferredReload=${this.deferredReload}
                .refreshing=${this.refreshing}
                @app-panel-close=${this.onAppPanelClose}
                @app-panel-retry=${(): void =>
                  void this.appController?.refreshActiveRequestStatus()}
                @app-panel-refresh-session=${(): void => void this.appController?.refreshBinding()}
                @app-panel-autoconfirm-change=${(e: CustomEvent<{ enabled: boolean }>): void =>
                  this.appController?.setAutoConfirm(Boolean(e.detail?.enabled))}
                @app-modify-open=${(): void => this.appController?.openModifyComposer()}
                @app-modify-close=${(): void => this.appController?.closeModifyComposer()}
                @app-modify-submit=${(e: CustomEvent<{ instructions: string }>): void =>
                  void this.appController?.submitModifyRequest(e.detail?.instructions ?? '')}
                @app-live-toggle=${this.onLiveToggle}
                @app-live-reload=${this.onLiveReload}
              ></scion-app-panel>
            </div>`
          : nothing}
        ${this.appState?.pendingProposal
          ? html`<scion-app-confirm-dialog
              ?open=${true}
              .proposal=${this.appState.pendingProposal}
              .submitting=${this.appState.submitting}
              .unavailableRetry=${this.appState.unavailableRetry}
              .errorMessage=${this.appState.dialogError}
              .returnFocusTo=${this.getAppFocusReturnTarget()}
              @app-confirm-submit=${(): void => void this.appController?.confirmProposal()}
              @app-confirm-retry=${(): void => void this.appController?.manualRetryProposal()}
              @app-confirm-cancel=${(): void =>
                this.appController?.cancelPendingProposal('user_declined')}
            ></scion-app-confirm-dialog>`
          : nothing}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-artifact-standalone-view': ScionArtifactStandaloneView;
  }
}
