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
 * Trusted-chrome dialog for interactive-app Live readiness and authorized
 * owner-agent resume (ptone/scion#13270).
 *
 * Renders outside the sandboxed app iframe and covers:
 * - Authorized resume confirmation ("Resume agent" / "Cancel")
 * - Unauthorized read-only asleep notice ("Close" only)
 * - In-progress waking / resuming status ("Cancel" aborts polling)
 * - Unavailable owner explanation ("Recheck" / "Cancel")
 * - Status-check error explanation ("Retry" / "Cancel")
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property } from 'lit/decorators.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';
import type { AppLiveReadinessState } from './app-live-readiness.js';

@customElement('scion-app-resume-dialog')
export class ScionAppResumeDialog extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);

  @property({ type: Boolean }) open = false;
  @property({ attribute: false }) readiness: AppLiveReadinessState | null = null;

  static override styles = [
    keyboardSafeDialogStyles,
    css`
      :host {
        display: block;
        --sl-z-index-dialog: 1100;
      }
      .dialog-body {
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
        font-size: 0.875rem;
        color: var(--scion-text);
      }
      .owner-row {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        padding: 0.5rem 0.75rem;
        border-radius: var(--scion-radius);
        background: var(--scion-bg);
        border: 1px solid var(--scion-border);
      }
      .owner-label {
        color: var(--scion-text-muted);
        font-size: 0.8125rem;
      }
      .owner-name {
        font-weight: 600;
      }
      .message-text {
        margin: 0;
        line-height: 1.5;
        color: var(--scion-text);
      }
      .status-note {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        padding: 0.6rem 0.75rem;
        border-radius: var(--scion-radius);
        border: 1px solid var(--scion-border);
        background: var(--scion-surface);
        color: var(--scion-text-muted);
        font-size: 0.8125rem;
      }
      .error-box {
        display: flex;
        align-items: flex-start;
        gap: 0.5rem;
        padding: 0.6rem 0.75rem;
        border-radius: var(--scion-radius);
        border: 1px solid var(--scion-warning-border);
        background: var(--scion-warning-bg);
        color: var(--scion-warning-text);
        font-size: 0.8125rem;
      }
      .footer-actions {
        display: flex;
        justify-content: flex-end;
        gap: 0.5rem;
      }
    `,
  ];

  private onRequestClose = (e: CustomEvent<{ source: string }>): void => {
    if (e.target !== e.currentTarget) return;
    e.preventDefault();
    this.dispatchCancel();
  };

  private onHide = (e: Event): void => {
    if (e.target !== e.currentTarget) return;
    if (this.open) {
      this.dispatchCancel();
    }
  };

  private dispatchCancel = (): void => {
    this.dispatchEvent(new CustomEvent('app-resume-cancel', { bubbles: true, composed: true }));
  };

  private dispatchConfirm = (): void => {
    this.dispatchEvent(new CustomEvent('app-resume-confirm', { bubbles: true, composed: true }));
  };

  private dispatchRecheck = (): void => {
    this.dispatchEvent(new CustomEvent('app-resume-recheck', { bubbles: true, composed: true }));
  };

  private dialogLabel(r: AppLiveReadinessState): string {
    switch (r.phase) {
      case 'resuming':
        return 'Resuming agent';
      case 'waking':
        return 'Waking agent';
      case 'checking':
        return 'Checking Live readiness';
      case 'unavailable_notice':
        return 'Owning agent unavailable';
      case 'error_notice':
        return 'Could not check Live readiness';
      case 'asleep_prompt':
        return r.canResumeOwner ? 'Resume owning agent?' : 'Owning agent is asleep';
      default:
        return 'Live readiness';
    }
  }

  override render() {
    const r = this.readiness;
    if (!this.open || !r || !r.dialogOpen) {
      return nothing;
    }

    const ownerName = r.ownerDisplayName || 'The owning agent';
    const isBusy = r.phase === 'checking' || r.phase === 'resuming' || r.phase === 'waking';

    return html`
      <sl-dialog
        ?open=${true}
        label=${this.dialogLabel(r)}
        data-testid="app-resume-dialog"
        data-readiness-phase=${r.phase}
        @sl-request-close=${this.onRequestClose}
        @sl-hide=${this.onHide}
      >
        <div class="dialog-body">
          ${r.ownerDisplayName
            ? html`
                <div class="owner-row">
                  <sl-icon name="cpu"></sl-icon>
                  <span class="owner-label">Owning agent</span>
                  <span class="owner-name" data-testid="app-resume-owner-name">
                    ${r.ownerDisplayName}
                  </span>
                </div>
              `
            : nothing}
          ${r.phase === 'asleep_prompt'
            ? r.canResumeOwner
              ? html`
                  <p class="message-text" data-testid="app-resume-message">
                    ${ownerName} is currently suspended. Resume it to turn on Live mode for this
                    app, or cancel to keep viewing the app as-is.
                  </p>
                `
              : html`
                  <p class="message-text" data-testid="app-resume-message">
                    ${ownerName} is currently suspended, and you do not have permission to resume
                    it. Live mode cannot be turned on until an authorized user resumes the agent.
                  </p>
                `
            : nothing}
          ${r.phase === 'resuming'
            ? html`
                <div
                  class="status-note"
                  role="status"
                  aria-live="polite"
                  data-testid="app-resume-status"
                >
                  <sl-icon name="arrow-repeat"></sl-icon>
                  <span>Resuming ${ownerName}…</span>
                </div>
              `
            : nothing}
          ${r.phase === 'waking'
            ? html`
                <div
                  class="status-note"
                  role="status"
                  aria-live="polite"
                  data-testid="app-resume-status"
                >
                  <sl-icon name="arrow-repeat"></sl-icon>
                  <span>Waking ${ownerName}… Waiting for it to become ready.</span>
                </div>
              `
            : nothing}
          ${r.phase === 'checking'
            ? html`
                <div
                  class="status-note"
                  role="status"
                  aria-live="polite"
                  data-testid="app-resume-status"
                >
                  <sl-icon name="arrow-repeat"></sl-icon>
                  <span>Checking ${ownerName} status…</span>
                </div>
              `
            : nothing}
          ${r.phase === 'unavailable_notice'
            ? html`
                <p class="message-text" data-testid="app-resume-message">
                  ${r.errorMessage ||
                  `${ownerName} is currently unavailable and cannot be resumed from here.`}
                </p>
              `
            : nothing}
          ${r.phase === 'error_notice'
            ? html`
                <div class="error-box" role="alert" data-testid="app-resume-error">
                  <sl-icon name="exclamation-triangle"></sl-icon>
                  <span>${r.errorMessage || 'Could not check owning agent status.'}</span>
                </div>
              `
            : nothing}
          ${r.phase === 'asleep_prompt' && r.errorMessage
            ? html`
                <div class="error-box" role="alert" data-testid="app-resume-error">
                  <sl-icon name="exclamation-triangle"></sl-icon>
                  <span>${r.errorMessage}</span>
                </div>
              `
            : nothing}
        </div>

        <div slot="footer" class="footer-actions">
          <sl-button
            variant="default"
            data-testid="app-resume-cancel"
            @click=${this.dispatchCancel}
          >
            ${r.phase === 'asleep_prompt' && !r.canResumeOwner ? 'Close' : 'Cancel'}
          </sl-button>
          ${r.phase === 'asleep_prompt' && r.canResumeOwner
            ? html`
                <sl-button
                  variant="primary"
                  data-testid="app-resume-confirm"
                  ?disabled=${isBusy}
                  @click=${this.dispatchConfirm}
                >
                  <sl-icon slot="prefix" name="play-circle"></sl-icon>
                  Resume agent
                </sl-button>
              `
            : nothing}
          ${r.phase === 'unavailable_notice'
            ? html`
                <sl-button
                  variant="primary"
                  data-testid="app-resume-recheck"
                  ?disabled=${isBusy}
                  @click=${this.dispatchRecheck}
                >
                  <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                  Recheck
                </sl-button>
              `
            : nothing}
          ${r.phase === 'error_notice'
            ? html`
                <sl-button
                  variant="primary"
                  data-testid="app-resume-retry"
                  ?disabled=${isBusy}
                  @click=${this.dispatchRecheck}
                >
                  <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                  Retry
                </sl-button>
              `
            : nothing}
        </div>
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-app-resume-dialog': ScionAppResumeDialog;
  }
}
