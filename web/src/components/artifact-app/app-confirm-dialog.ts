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
 * Trusted confirmation dialog rendered outside the sandboxed iframe before any
 * interactive app action is admitted to the Hub (ptone/scion#12159).
 *
 * Shows owning agent display name, action label, and normalized plain-text
 * input fields. Never auto-submits or auto-replays.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property } from 'lit/decorators.js';
import type { AppActionContract, AppScalarValue } from '../../client/artifacts-app.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';

export interface AppPendingProposal {
  mountId: string;
  generation: number;
  correlationId: string;
  ownerDisplayName: string;
  action: AppActionContract;
  normalizedInput: Record<string, AppScalarValue>;
}

@customElement('scion-app-confirm-dialog')
export class ScionAppConfirmDialog extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);

  @property({ type: Boolean }) open = false;
  @property({ attribute: false }) proposal: AppPendingProposal | null = null;
  @property({ type: Boolean }) submitting = false;
  @property({ type: Boolean }) unavailableRetry = false;
  @property({ type: String }) errorMessage = '';
  @property({ attribute: false }) returnFocusTo: HTMLElement | null = null;

  private previousFocusEl: HTMLElement | null = null;
  private focusRestored = false;

  static override styles = [
    keyboardSafeDialogStyles,
    css`
      :host {
        display: block;
      }
      .confirm-meta {
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
        font-size: 0.875rem;
        color: var(--scion-text);
      }
      .dest-row {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        padding: 0.5rem 0.75rem;
        border-radius: var(--scion-radius);
        background: var(--scion-bg);
        border: 1px solid var(--scion-border);
      }
      .dest-label {
        color: var(--scion-text-muted);
        font-size: 0.8125rem;
      }
      .dest-value {
        font-weight: 600;
      }
      .fields-heading {
        font-size: 0.75rem;
        font-weight: 600;
        text-transform: uppercase;
        letter-spacing: 0.04em;
        color: var(--scion-text-muted);
        margin: 0.25rem 0 0;
      }
      .field-list {
        margin: 0;
        padding: 0.5rem 0.75rem;
        border-radius: var(--scion-radius);
        border: 1px solid var(--scion-border);
        background: var(--scion-surface);
        display: grid;
        grid-template-columns: minmax(6rem, auto) 1fr;
        gap: 0.35rem 0.75rem;
      }
      .field-list dt {
        font-family: var(--scion-font-mono);
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
        word-break: break-word;
      }
      .field-list dd {
        margin: 0;
        font-size: 0.875rem;
        color: var(--scion-text);
        white-space: pre-wrap;
        word-break: break-word;
      }
      .field-empty {
        padding: 0.5rem 0.75rem;
        border-radius: var(--scion-radius);
        border: 1px solid var(--scion-border);
        background: var(--scion-surface);
        color: var(--scion-text-muted);
        font-size: 0.8125rem;
      }
      .privacy-note {
        display: flex;
        align-items: flex-start;
        gap: 0.45rem;
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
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
    `,
  ];

  override connectedCallback(): void {
    super.connectedCallback();
    if (this.open && this.proposal) {
      this.captureReturnFocus();
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.restoreFocus();
  }

  override updated(changed: Map<string, unknown>): void {
    if (changed.has('open') || changed.has('proposal')) {
      if (this.open && this.proposal) {
        this.captureReturnFocus();
      }
    }
  }

  private captureReturnFocus(): void {
    this.focusRestored = false;
    if (this.returnFocusTo && this.returnFocusTo.isConnected) {
      this.previousFocusEl = this.returnFocusTo;
      return;
    }
    if (this.previousFocusEl && this.previousFocusEl.isConnected) return;
    let active: Element | null = document.activeElement;
    while (active && active.shadowRoot && active.shadowRoot.activeElement) {
      if (active === this) break;
      active = active.shadowRoot.activeElement;
    }
    if (active instanceof HTMLElement && active !== this && !this.contains(active)) {
      this.previousFocusEl = active;
    }
  }

  private restoreFocus(): void {
    if (this.focusRestored) return;
    this.focusRestored = true;
    const target =
      this.returnFocusTo && this.returnFocusTo.isConnected
        ? this.returnFocusTo
        : this.previousFocusEl && this.previousFocusEl.isConnected
          ? this.previousFocusEl
          : null;
    this.previousFocusEl = null;
    if (target) {
      queueMicrotask(() => {
        if (target.isConnected) {
          target.focus();
        }
      });
    }
  }

  private onDialogAfterShow = (e: Event): void => {
    if (e.composedPath()[0] !== e.currentTarget) return;
    const primary = this.shadowRoot?.querySelector(
      '[data-confirm-submit]:not([disabled]), [data-confirm-cancel]'
    ) as HTMLElement | null;
    primary?.focus();
  };

  private onDialogHide = (e: Event): void => {
    if (e.composedPath()[0] !== e.currentTarget) return;
    if (this.open) {
      this.dispatchEvent(new CustomEvent('app-confirm-cancel', { bubbles: true, composed: true }));
    }
  };

  private onDialogAfterHide = (e: Event): void => {
    if (e.composedPath()[0] !== e.currentTarget) return;
    this.restoreFocus();
  };

  private onCancelClick = (): void => {
    this.dispatchEvent(new CustomEvent('app-confirm-cancel', { bubbles: true, composed: true }));
  };

  private onConfirmClick = (): void => {
    const evName = this.unavailableRetry ? 'app-confirm-retry' : 'app-confirm-submit';
    this.dispatchEvent(new CustomEvent(evName, { bubbles: true, composed: true }));
  };

  override render() {
    const p = this.proposal;
    const entries = p
      ? Object.entries(p.normalizedInput).sort(([a], [b]) => a.localeCompare(b))
      : [];
    const ownerName = p ? p.ownerDisplayName || 'Owning agent' : '';
    const fieldSummary =
      entries.length > 0 ? entries.map(([k, v]) => `${k}: ${String(v)}`).join(', ') : 'none';
    const srSummary = p
      ? `Confirm action ${p.action.label} with destination agent ${ownerName}. Normalized input fields: ${fieldSummary}.`
      : '';

    return html`
      <sl-dialog
        label=${p ? `Confirm action: ${p.action.label}` : 'Confirm app action'}
        ?open=${this.open && p !== null}
        @sl-after-show=${this.onDialogAfterShow}
        @sl-hide=${this.onDialogHide}
        @sl-after-hide=${this.onDialogAfterHide}
      >
        ${p
          ? html`
              <div
                id="app-confirm-summary"
                class="sr-only"
                role="status"
                aria-live="polite"
                aria-atomic="true"
                data-confirm-sr-summary
              >
                ${srSummary}
              </div>
              <div class="confirm-meta" aria-describedby="app-confirm-summary">
                <div class="dest-row">
                  <sl-icon name="cpu"></sl-icon>
                  <span class="dest-label">Destination agent:</span>
                  <span class="dest-value" data-confirm-owner>${ownerName}</span>
                </div>
                <div class="dest-row">
                  <sl-icon name="lightning-charge"></sl-icon>
                  <span class="dest-label">Action:</span>
                  <span class="dest-value" data-confirm-action>${p.action.label}</span>
                </div>
                <div class="fields-heading" id="app-confirm-fields-heading">Input fields</div>
                ${entries.length > 0
                  ? html`
                      <dl
                        class="field-list"
                        aria-labelledby="app-confirm-fields-heading"
                        data-confirm-fields
                      >
                        ${entries.map(
                          ([k, v]) => html`
                            <dt>${k}</dt>
                            <dd>${String(v)}</dd>
                          `
                        )}
                      </dl>
                    `
                  : html`
                      <div
                        class="field-empty"
                        aria-labelledby="app-confirm-fields-heading"
                        data-confirm-fields
                      >
                        No input fields
                      </div>
                    `}
                ${this.errorMessage
                  ? html`
                      <div class="error-box" role="alert" data-confirm-error>
                        <sl-icon name="exclamation-triangle"></sl-icon>
                        <span>${this.errorMessage}</span>
                      </div>
                    `
                  : nothing}
                <div class="privacy-note">
                  <sl-icon name="shield-lock"></sl-icon>
                  <span>
                    This request is sent to the owning agent and the answer is rendered as plain
                    text in Scion for you only.
                  </span>
                </div>
              </div>
            `
          : nothing}
        <div slot="footer" class="footer-actions">
          <sl-button
            size="small"
            data-confirm-cancel
            ?disabled=${this.submitting}
            @click=${this.onCancelClick}
          >
            Cancel
          </sl-button>
          <sl-button
            size="small"
            variant="primary"
            data-confirm-submit
            ?loading=${this.submitting}
            ?disabled=${this.submitting || !p}
            @click=${this.onConfirmClick}
          >
            ${this.unavailableRetry ? 'Retry' : 'Confirm & run'}
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-app-confirm-dialog': ScionAppConfirmDialog;
  }
}
