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
 * Voice Mode Diagnostics & Opt-In Debug Transcript panel (`ptone/scion#12597`).
 *
 * Mounted inside the `/voice` status card ONLY when `hub.voice_debug_transcript`
 * is enabled (lazy-loaded by `<scion-page-voice>`).
 *
 * Key invariants:
 * - Active Hub-authoritative banner (`Transcript log on · <remaining> · Stop log`)
 *   and persistent `Stop unconfirmed · Retry stop` warning render directly in the
 *   `/voice` status card OUTSIDE the collapsed Diagnostics `<details>` disclosure.
 * - Zero global header chrome (`<scion-header>` and `<scion-voice-mic-button>`
 *   remain completely unchanged).
 * - Content-free `Copy diagnostics` output is 100% text-free and byte-identical
 *   whether debug transcript logging is ON or OFF.
 * - Leaving `/voice` (unmount) stops local reporting, fences off-page turns,
 *   and requests server Stop without changing the global mic; returning
 *   reconciles status and never auto-restarts.
 * - Review drawer and export preview are lazy-loaded on demand.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import type {
  VoiceController,
  VoiceControllerState,
  VoicePlaybackMetrics,
} from '../../client/voice-controller.js';
import { onVoiceAccountTeardown } from '../../client/voice-controller.js';
import {
  getVoiceDebugTranscriptController,
  type VoiceDebugTranscriptController,
} from '../../client/voice-debug-transcript-controller.js';
import type { VoiceDebugTranscriptControllerState } from '../../client/voice-debug-transcript-types.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';
import { formatInstant } from '../../utils/time.js';

/** Content-free diagnostics payload (strictly isolated from #12597 transcript text). */
export interface ContentFreeVoiceDiagnostics {
  readonly schema: 'voice_diag_content_free_v1';
  readonly micState: string;
  readonly connectionState: string;
  readonly midSpeechUnderruns: number;
  readonly playbackMetrics?: VoicePlaybackMetrics | undefined;
  readonly inputMeter: unknown;
}

/**
 * Builds the 100% text-free `Copy diagnostics` JSON payload.
 * Intentionally ignores all `#12597` debug transcript state so output is
 * byte-identical whether debug transcript logging is ON or OFF.
 */
export function buildContentFreeDiagnosticsJson(
  voiceState: Pick<
    VoiceControllerState,
    'micState' | 'connectionState' | 'midSpeechUnderruns' | 'inputMeter'
  > &
    Partial<Pick<VoiceControllerState, 'playbackMetrics'>>
): string {
  const payload: ContentFreeVoiceDiagnostics = {
    schema: 'voice_diag_content_free_v1',
    micState: voiceState.micState,
    connectionState: voiceState.connectionState,
    midSpeechUnderruns: voiceState.midSpeechUnderruns,
    ...(voiceState.playbackMetrics ? { playbackMetrics: voiceState.playbackMetrics } : {}),
    inputMeter: voiceState.inputMeter,
  };
  return JSON.stringify(payload, null, 2);
}

function formatRemainingWindow(iso: string | null, nowMs: number): string | null {
  if (!iso) return null;
  const target = Date.parse(iso);
  if (!Number.isFinite(target)) return null;
  const diffSec = Math.max(0, Math.ceil((target - nowMs) / 1000));
  if (diffSec < 60) return `${diffSec}s left`;
  const mins = Math.ceil(diffSec / 60);
  if (mins < 60) return `${mins}m left`;
  const hours = Math.floor(mins / 60);
  const remMins = mins % 60;
  return remMins > 0 ? `${hours}h ${remMins}m left` : `${hours}h left`;
}

function formatProviderName(provider: string | null | undefined): string {
  switch (provider) {
    case 'gemini':
      return 'Gemini Live';
    case 'openai':
      return 'OpenAI Realtime';
    case 'simulator':
      return 'Simulator';
    default:
      return 'Active Voice Provider';
  }
}

function formatCutoff(
  iso: string | null | undefined,
  fallbackLabel: string | null | undefined
): string {
  if (iso && Number.isFinite(Date.parse(iso))) {
    return formatInstant(iso, 'datetime');
  }
  if (fallbackLabel) return fallbackLabel;
  return 'Policy-configured cutoff (pending final policy)';
}

@customElement('scion-voice-debug-transcript-panel')
export class ScionVoiceDebugTranscriptPanel extends LitElement {
  @property({ attribute: false })
  voiceController: VoiceController | null = null;

  @property({ attribute: false })
  voiceState: VoiceControllerState | null = null;

  /** Injectable controller seam for unit tests; defaults to singleton. */
  @property({ attribute: false })
  debugController: VoiceDebugTranscriptController | null = null;

  @state() private debugState: VoiceDebugTranscriptControllerState =
    getVoiceDebugTranscriptController().getState();
  @state() private startDialogOpen = false;
  @state() private deleteDialogOpen = false;
  @state() private drawerOpen = false;
  @state() private drawerMode: 'review' | 'export' = 'review';
  @state() private drawerModuleLoaded = false;
  @state() private copiedDiagnostics = false;
  @state() private liveAnnouncement = '';
  @state() private tickMs = Date.now();

  readonly _dialogKeyboard = new DialogKeyboardController(this);

  private unsubscribeDebug: (() => void) | null = null;
  private unsubscribeAccountTeardown: (() => void) | null = null;
  private countdownTimer: ReturnType<typeof setInterval> | null = null;
  private returnFocusEl: HTMLElement | null = null;

  static override styles = [
    keyboardSafeDialogStyles,
    css`
      :host {
        display: block;
        margin-top: 0.875rem;
      }

      .active-banner,
      .warning-banner,
      .confirmed-banner {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        justify-content: space-between;
        gap: 0.625rem;
        padding: 0.75rem 0.875rem;
        border-radius: var(--scion-radius);
        font-size: 0.875rem;
        margin-bottom: 0.75rem;
        overflow-wrap: anywhere;
      }

      .active-banner {
        border: 1px solid var(--scion-primary);
        background: var(--scion-bg-subtle);
        color: var(--scion-text);
      }

      .warning-banner {
        border: 1px solid var(--scion-error-border);
        background: var(--scion-error-bg);
        color: var(--scion-error-text);
      }

      .confirmed-banner {
        border: 1px solid var(--scion-border);
        background: var(--scion-bg-subtle);
        color: var(--scion-text);
      }

      .banner-copy {
        display: flex;
        flex-direction: column;
        gap: 0.25rem;
        min-width: 0;
        flex: 1 1 12rem;
      }

      .banner-title {
        display: inline-flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.375rem;
        font-weight: 600;
      }

      .banner-detail {
        margin: 0;
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
      }

      .warning-banner .banner-detail {
        color: var(--scion-error-text);
      }

      .diagnostics-disclosure {
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        background: var(--scion-bg-subtle);
        padding: 0.625rem 0.875rem;
      }

      .diagnostics-disclosure summary {
        cursor: pointer;
        font-size: 0.875rem;
        font-weight: 600;
        color: var(--scion-text);
        min-height: 44px;
        display: flex;
        align-items: center;
      }

      .diagnostics-body {
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
        padding-top: 0.5rem;
        border-top: 1px solid var(--scion-border);
        margin-top: 0.375rem;
      }

      .diag-group {
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
      }

      .diag-group-label {
        font-size: 0.75rem;
        font-weight: 600;
        color: var(--scion-text-muted);
        text-transform: uppercase;
        letter-spacing: 0.02em;
      }

      .diag-note {
        margin: 0;
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
        overflow-wrap: anywhere;
      }

      .button-row {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.5rem;
      }

      .action-button {
        display: inline-flex;
        align-items: center;
        justify-content: center;
        gap: 0.375rem;
        min-height: 44px;
        min-width: 44px;
        padding: 0.5rem 0.875rem;
        border-radius: var(--scion-radius);
        border: 1px solid var(--scion-border);
        background: var(--scion-surface);
        color: var(--scion-text);
        font-size: 0.875rem;
        font-weight: 500;
        cursor: pointer;
        max-width: 100%;
        text-align: center;
      }

      .action-button:disabled {
        opacity: 0.55;
        cursor: not-allowed;
      }

      .action-button.primary {
        background: var(--scion-primary);
        border-color: var(--scion-primary);
        color: var(--scion-surface);
      }

      .action-button.danger {
        border-color: var(--scion-danger-500);
        color: var(--scion-danger-600);
      }

      .dialog-section {
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
        font-size: 0.875rem;
        color: var(--scion-text);
        line-height: 1.5;
      }

      .dialog-section p {
        margin: 0;
        overflow-wrap: anywhere;
      }

      .coverage-list {
        list-style: none;
        margin: 0;
        padding: 0;
        display: flex;
        flex-direction: column;
        gap: 0.375rem;
      }

      .coverage-item {
        display: flex;
        flex-wrap: wrap;
        align-items: baseline;
        justify-content: space-between;
        gap: 0.375rem;
        padding: 0.375rem 0.625rem;
        border-radius: var(--scion-radius-sm);
        border: 1px solid var(--scion-border);
        background: var(--scion-bg-subtle);
        font-size: 0.8125rem;
      }

      .coverage-status {
        font-weight: 600;
        color: var(--scion-text-muted);
      }

      .coverage-status[data-available='true'] {
        color: var(--scion-success-600);
      }

      .dialog-alert {
        padding: 0.625rem 0.75rem;
        border-radius: var(--scion-radius-sm);
        border: 1px solid var(--scion-error-border);
        background: var(--scion-error-bg);
        color: var(--scion-error-text);
        font-size: 0.8125rem;
      }

      .dialog-link {
        color: var(--scion-primary);
        text-decoration: underline;
        font-size: 0.875rem;
      }

      .dialog-footer {
        display: flex;
        flex-wrap: wrap;
        justify-content: flex-end;
        gap: 0.5rem;
        width: 100%;
      }

      .sr-only {
        position: absolute;
        width: 1px;
        height: 1px;
        margin: -1px;
        padding: 0;
        overflow: hidden;
        clip: rect(0, 0, 0, 0);
        white-space: nowrap;
        border: 0;
      }

      @media (prefers-reduced-motion: reduce) {
        * {
          transition: none !important;
          animation: none !important;
        }
      }
    `,
  ];

  private controller(): VoiceDebugTranscriptController {
    return this.debugController ?? getVoiceDebugTranscriptController();
  }

  override connectedCallback(): void {
    super.connectedCallback();
    const ctrl = this.controller();
    this.unsubscribeDebug = ctrl.subscribe((next) => {
      const prevCleared = this.debugState.clearedReason;
      this.debugState = next;
      if (next.clearedReason && next.clearedReason !== prevCleared) {
        if (next.clearedReason === 'account_teardown') {
          this.startDialogOpen = false;
          this.deleteDialogOpen = false;
          this.drawerOpen = false;
        }
      }
    });
    this.unsubscribeAccountTeardown = onVoiceAccountTeardown(() => {
      ctrl.handleAccountTeardown();
    });
    ctrl.onVoicePageMounted();
    this.countdownTimer = setInterval(() => {
      if (this.debugState.status.active) {
        this.tickMs = Date.now();
      }
    }, 15_000);
  }

  override updated(changed: Map<string, unknown>): void {
    if (changed.has('voiceState') && this.voiceState) {
      this.controller().onVoiceConnectionStateChanged(this.voiceState.connectionState);
    }
  }

  override disconnectedCallback(): void {
    if (this.countdownTimer !== null) {
      clearInterval(this.countdownTimer);
      this.countdownTimer = null;
    }
    this.unsubscribeAccountTeardown?.();
    this.unsubscribeAccountTeardown = null;
    this.unsubscribeDebug?.();
    this.unsubscribeDebug = null;
    this.controller().onVoicePageUnmounted();
    super.disconnectedCallback();
  }

  private announce(message: string): void {
    // Never announce transcript content or countdown ticks; status confirmations only.
    this.liveAnnouncement = '';
    queueMicrotask(() => {
      this.liveAnnouncement = message;
    });
  }

  private rememberTrigger(e: Event): void {
    const target = e.currentTarget as HTMLElement | null;
    if (target) this.returnFocusEl = target;
  }

  private restoreFocus(): void {
    const el = this.returnFocusEl;
    this.returnFocusEl = null;
    if (el && el.isConnected) {
      queueMicrotask(() => el.focus());
    }
  }

  private async handleCopyDiagnostics(): Promise<void> {
    const state = this.voiceState ?? {
      micState: 'mic_off',
      connectionState: 'disconnected',
      midSpeechUnderruns: 0,
      inputMeter: null,
    };
    const payload = buildContentFreeDiagnosticsJson(state);
    try {
      await navigator.clipboard?.writeText(payload);
      this.copiedDiagnostics = true;
      this.announce('Content-free diagnostics copied.');
      setTimeout(() => {
        this.copiedDiagnostics = false;
      }, 2500);
    } catch {
      this.announce('Could not copy diagnostics.');
    }
  }

  private openStartDialog(e: Event): void {
    this.rememberTrigger(e);
    this.controller().clearError();
    this.startDialogOpen = true;
  }

  private closeStartDialog(): void {
    this.startDialogOpen = false;
    this.restoreFocus();
  }

  private async confirmStart(): Promise<void> {
    const ok = await this.controller().startLog();
    if (!ok) return;
    this.startDialogOpen = false;
    const cutoff = formatCutoff(
      this.debugState.status.capture_expires_at,
      this.debugState.status.capture_window_label
    );
    this.announce(`Debug transcript log started. Capture runs until ${cutoff}.`);
    this.restoreFocus();
  }

  private async handleStopLog(): Promise<void> {
    const ok = await this.controller().stopLog();
    if (ok) {
      const expiry = formatCutoff(
        this.debugState.status.expires_at,
        this.debugState.status.retention_window_label
      );
      this.announce(
        `Debug transcript log stopped on server. Captured entries remain private until ${expiry}.`
      );
    }
  }

  private openDeleteDialog(e: Event): void {
    this.rememberTrigger(e);
    this.controller().clearError();
    this.deleteDialogOpen = true;
  }

  private closeDeleteDialog(): void {
    this.deleteDialogOpen = false;
    this.restoreFocus();
  }

  private async confirmDelete(): Promise<void> {
    const ok = await this.controller().deleteLog();
    if (!ok) return;
    this.deleteDialogOpen = false;
    this.drawerOpen = false;
    this.announce('Debug transcript log deleted.');
    this.restoreFocus();
  }

  private async openDrawer(mode: 'review' | 'export', e: Event): Promise<void> {
    this.rememberTrigger(e);
    this.drawerMode = mode;
    if (!this.drawerModuleLoaded) {
      await import('./voice-debug-transcript-drawer.js');
      this.drawerModuleLoaded = true;
    }
    this.drawerOpen = true;
    void this.controller().loadEntries();
  }

  private handleDrawerClose(): void {
    this.drawerOpen = false;
    this.restoreFocus();
  }

  private handleDrawerExportConfirmed(): void {
    this.announce('Selected debug transcript entries exported.');
  }

  private handleStartDialogHide(e: Event): void {
    if (e.composedPath()[0] !== e.currentTarget) return;
    this.closeStartDialog();
  }

  private handleDeleteDialogHide(e: Event): void {
    if (e.composedPath()[0] !== e.currentTarget) return;
    this.closeDeleteDialog();
  }

  private renderStatusBanner(): TemplateResult | typeof nothing {
    const { status, stopUnconfirmed, hubStopConfirmed, stopping } = this.debugState;

    if (stopUnconfirmed) {
      const cutoff = formatCutoff(status.capture_expires_at, status.capture_window_label);
      return html`
        <div class="warning-banner" role="alert" data-debug-transcript-banner="stop-unconfirmed">
          <div class="banner-copy">
            <span class="banner-title">
              <sl-icon name="exclamation-triangle" aria-hidden="true"></sl-icon>
              Stop unconfirmed
            </span>
            <p class="banner-detail">
              Local reporting stopped, but server stop is not yet confirmed. Server capture may
              continue until ${cutoff}.
            </p>
          </div>
          <button
            type="button"
            class="action-button danger"
            data-debug-retry-stop
            ?disabled=${stopping}
            @click=${() => void this.handleStopLog()}
          >
            ${stopping ? 'Retrying…' : 'Retry stop'}
          </button>
        </div>
      `;
    }

    if (status.active) {
      const remaining = formatRemainingWindow(status.capture_expires_at, this.tickMs);
      return html`
        <div class="active-banner" data-debug-transcript-banner="active">
          <div class="banner-copy">
            <span class="banner-title">
              <sl-icon name="file-earmark-text" aria-hidden="true"></sl-icon>
              Transcript log on${remaining ? ` · ${remaining}` : ''}
            </span>
            <p class="banner-detail">
              Scoped to this Voice page. Capture stops automatically at
              ${formatCutoff(status.capture_expires_at, status.capture_window_label)}.
            </p>
          </div>
          <button
            type="button"
            class="action-button danger"
            data-debug-stop-log
            ?disabled=${stopping}
            @click=${() => void this.handleStopLog()}
          >
            ${stopping ? 'Stopping…' : 'Stop log'}
          </button>
        </div>
      `;
    }

    if (hubStopConfirmed && status.log_session_id) {
      return html`
        <div class="confirmed-banner" data-debug-transcript-banner="stopped">
          <div class="banner-copy">
            <span class="banner-title">
              <sl-icon name="check-circle" aria-hidden="true"></sl-icon>
              Hub stop confirmed
            </span>
            <p class="banner-detail">
              Capture stopped on server. Stored entries remain private until
              ${formatCutoff(status.expires_at, status.retention_window_label)} or earlier via
              Delete log.
            </p>
          </div>
        </div>
      `;
    }

    return nothing;
  }

  private renderStartDialog(): TemplateResult {
    const { status, starting, error } = this.debugState;
    const providerLabel = formatProviderName(status.provider_family);
    const captureCutoff = formatCutoff(
      status.capture_expires_at,
      status.capture_window_label ?? 'Server-configured capture window (policy pending)'
    );
    const retentionCutoff = formatCutoff(
      status.expires_at,
      status.retention_window_label ?? 'Server-configured retention window (policy pending)'
    );

    return html`
      <sl-dialog
        label="Start debug transcript log?"
        data-debug-start-dialog
        ?open=${this.startDialogOpen}
        @sl-hide=${this.handleStartDialogHide}
      >
        <div class="dialog-section">
          <p>
            Capture turns for troubleshooting with <strong>${providerLabel}</strong>. Logging starts
            only for turns after you confirm (no backfill, no microphone activation, no automatic
            restart).
          </p>

          <ul class="coverage-list" aria-label="Captured fields for this provider">
            <li class="coverage-item">
              <span>User input transcription</span>
              <span class="coverage-status" data-available="false">
                Unavailable in v1 (not recorded)
              </span>
            </li>
            <li class="coverage-item">
              <span>Translation</span>
              <span class="coverage-status" data-available="false">
                Unavailable (not supported)
              </span>
            </li>
            <li class="coverage-item">
              <span>Intended wording &amp; provider output transcript</span>
              <span class="coverage-status" data-available="true">Available</span>
            </li>
            <li class="coverage-item">
              <span>Browser playback status</span>
              <span class="coverage-status" data-available="true">Available</span>
            </li>
          </ul>

          <p>
            No raw audio is recorded. If input transcription is enabled in the future, possible
            bystander speech picked up by your microphone may also be transcribed.
          </p>

          <p data-debug-scope-notice>
            This log is scoped to this Voice page. Navigating away from Voice requests a stop
            (without turning off your microphone) and excludes subsequent off-page turns. Logging
            never restarts automatically when you return.
          </p>

          <p>
            <strong>Capture stops automatically at:</strong> ${captureCutoff} (or when server stop
            is confirmed).<br />
            <strong>Stored entries expire at:</strong> ${retentionCutoff} (or earlier via Delete
            log).
          </p>

          <p>
            <a class="dialog-link" href="/profile/voice" data-debug-privacy-link>
              Read full debug transcript privacy statement on Profile → Voice
            </a>
          </p>

          ${error ? html`<div class="dialog-alert" role="alert">${error}</div>` : nothing}
        </div>

        <div slot="footer" class="dialog-footer">
          <button
            type="button"
            class="action-button"
            data-debug-start-cancel
            @click=${this.closeStartDialog}
          >
            Cancel
          </button>
          <button
            type="button"
            class="action-button primary"
            data-debug-start-confirm
            ?disabled=${starting}
            @click=${() => void this.confirmStart()}
          >
            ${starting ? 'Starting…' : 'Start transcript log'}
          </button>
        </div>
      </sl-dialog>
    `;
  }

  private renderDeleteDialog(): TemplateResult {
    const { deleting, error } = this.debugState;
    return html`
      <sl-dialog
        label="Delete debug transcript log?"
        data-debug-delete-dialog
        ?open=${this.deleteDialogOpen}
        @sl-hide=${this.handleDeleteDialogHide}
      >
        <div class="dialog-section">
          <p>
            This requests immediate capture stop and removal of this debug transcript log. Original
            conversation messages and any copies you already exported outside Scion are not
            affected.
          </p>
          ${error ? html`<div class="dialog-alert" role="alert">${error}</div>` : nothing}
        </div>

        <div slot="footer" class="dialog-footer">
          <button
            type="button"
            class="action-button"
            data-debug-delete-cancel
            @click=${this.closeDeleteDialog}
          >
            Cancel
          </button>
          <button
            type="button"
            class="action-button danger"
            data-debug-delete-confirm
            ?disabled=${deleting}
            @click=${() => void this.confirmDelete()}
          >
            ${deleting ? 'Deleting…' : 'Delete log'}
          </button>
        </div>
      </sl-dialog>
    `;
  }

  override render(): TemplateResult {
    const { status, entries, stopUnconfirmed } = this.debugState;
    const hasLog =
      Boolean(status.log_session_id) ||
      status.entry_count > 0 ||
      entries.length > 0 ||
      status.active;

    return html`
      ${this.renderStatusBanner()}

      <details class="diagnostics-disclosure" data-voice-diagnostics>
        <summary>Diagnostics</summary>
        <div class="diagnostics-body">
          <div class="diag-group" data-content-free-diagnostics>
            <span class="diag-group-label">Content-free diagnostics</span>
            <p class="diag-note">
              Contains timing and transport counters only — never includes spoken or reply text.
            </p>
            <div class="button-row">
              <button
                type="button"
                class="action-button"
                data-copy-diagnostics
                @click=${() => void this.handleCopyDiagnostics()}
              >
                <sl-icon name="clipboard" aria-hidden="true"></sl-icon>
                ${this.copiedDiagnostics ? 'Diagnostics copied' : 'Copy diagnostics'}
              </button>
            </div>
          </div>

          <div class="diag-group" data-debug-transcript-controls>
            <span class="diag-group-label">Opt-in debug transcript log</span>
            <p class="diag-note">
              Off by default. Scoped to this Voice page. Separate from your microphone and from
              content-free diagnostics.
            </p>
            <div class="button-row">
              ${!status.active && !stopUnconfirmed
                ? html`
                    <button
                      type="button"
                      class="action-button"
                      data-debug-start-trigger
                      @click=${this.openStartDialog}
                    >
                      Start transcript log
                    </button>
                  `
                : nothing}
              ${hasLog
                ? html`
                    <button
                      type="button"
                      class="action-button"
                      data-debug-review-trigger
                      @click=${(e: Event) => void this.openDrawer('review', e)}
                    >
                      <sl-icon name="eye" aria-hidden="true"></sl-icon>
                      Review privately
                    </button>
                    <button
                      type="button"
                      class="action-button"
                      data-debug-export-trigger
                      @click=${(e: Event) => void this.openDrawer('export', e)}
                    >
                      <sl-icon name="download" aria-hidden="true"></sl-icon>
                      Export selected
                    </button>
                    <button
                      type="button"
                      class="action-button danger"
                      data-debug-delete-trigger
                      @click=${this.openDeleteDialog}
                    >
                      Delete log
                    </button>
                  `
                : nothing}
            </div>
          </div>
        </div>
      </details>

      ${this.renderStartDialog()} ${this.renderDeleteDialog()}
      ${this.drawerModuleLoaded
        ? html`
            <scion-voice-debug-transcript-drawer
              .open=${this.drawerOpen}
              .mode=${this.drawerMode}
              .debugController=${this.controller()}
              @drawer-close=${this.handleDrawerClose}
              @export-confirmed=${this.handleDrawerExportConfirmed}
            ></scion-voice-debug-transcript-drawer>
          `
        : nothing}

      <div
        class="sr-only"
        role="status"
        aria-live="polite"
        aria-atomic="true"
        data-debug-transcript-announcer
      >
        ${this.liveAnnouncement}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-voice-debug-transcript-panel': ScionVoiceDebugTranscriptPanel;
  }
}
