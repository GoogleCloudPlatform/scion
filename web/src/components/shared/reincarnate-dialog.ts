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
 * Reincarnate choice dialog component (ptone/scion#9845).
 *
 * Lets the user choose between "Reincarnate now" (hard stop + reprovision)
 * and "Ask the agent to prepare" (send a message requesting a graceful handoff
 * and self-reincarnation).
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import {
  REINCARNATE_CONFIRM_MESSAGE,
  REINCARNATE_CUSTOM_INSTRUCTIONS_MAX_LENGTH,
} from '../../shared/agent-reincarnate.js';
import { fieldLabel } from '../../shared/agent-pending-config.js';
import type { ReincarnationPlan } from '../../shared/types.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from './dialog-keyboard.js';
import { autoResizeTextareaStyles } from './styles.js';

export type ReincarnateChoiceMode = 'now' | 'prepare';

export interface ReincarnateChoiceDetail {
  mode: ReincarnateChoiceMode;
  customInstructions?: string;
}

@customElement('scion-reincarnate-dialog')
export class ScionReincarnateDialog extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);

  /** Whether the dialog is open. */
  @property({ type: Boolean, reflect: true }) open = false;

  /** Agent display name for the dialog heading. */
  @property({ type: String }) agentName = '';

  /** Whether "Ask the agent to prepare" is currently available. */
  @property({ type: Boolean }) prepareAvailable = false;

  /** Explanation displayed when "Ask the agent to prepare" is disabled. */
  @property({ type: String }) prepareUnavailableReason = '';

  /** True while the chosen action is being submitted. */
  @property({ type: Boolean }) busy = false;

  /** Optional dry-run reincarnation plan to preview before confirming. */
  @property({ attribute: false }) plan: ReincarnationPlan | null = null;

  /** True while the dry-run plan is being fetched. */
  @property({ type: Boolean }) planLoading = false;

  /** Non-empty when fetching the dry-run plan failed. */
  @property({ type: String }) planError = '';

  /**
   * When true, omit the "Ask the agent to prepare" choice and show only
   * the immediate reincarnation confirmation and plan summary.
   */
  @property({ type: Boolean }) hidePrepare = false;

  @state() private selectedMode: ReincarnateChoiceMode = 'now';
  @state() private customInstructions = '';

  static override styles = [
    keyboardSafeDialogStyles,
    autoResizeTextareaStyles,
    css`
      :host {
        display: contents;
      }

      sl-radio-group::part(form-control-label) {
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

      .options {
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }

      .option-card {
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        padding: 0.875rem 1rem;
        background: var(--scion-surface);
        transition: border-color 150ms ease;
      }

      .option-card.selected {
        border-color: var(--scion-primary);
      }

      .option-card.disabled {
        background: var(--scion-bg-subtle);
      }

      sl-radio {
        width: 100%;
      }

      sl-radio::part(base) {
        align-items: flex-start;
      }

      .option-title {
        font-weight: 600;
        color: var(--scion-text);
        line-height: 1.3;
      }

      .option-desc {
        margin-top: 0.25rem;
        font-size: var(--sl-font-size-small);
        color: var(--scion-text-secondary);
        line-height: 1.45;
      }

      .option-reason {
        margin-top: 0.375rem;
        font-size: var(--sl-font-size-small);
        color: var(--scion-text-muted);
        line-height: 1.4;
      }

      .custom-instructions {
        margin-top: 0.875rem;
      }

      .confirm-message {
        margin: 0;
        color: var(--scion-text);
        line-height: 1.5;
      }

      .plan-loading {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        margin-top: 0.875rem;
        font-size: var(--sl-font-size-small);
        color: var(--scion-text-secondary);
      }

      .plan-error {
        margin-top: 0.875rem;
      }

      .plan-summary {
        margin-top: 0.875rem;
        padding: 0.75rem 0.875rem;
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        background: var(--scion-bg-subtle);
        display: flex;
        flex-direction: column;
        gap: 0.625rem;
        font-size: var(--sl-font-size-small);
      }

      .plan-section-title {
        font-weight: 600;
        color: var(--scion-text);
        margin-bottom: 0.25rem;
      }

      .plan-changes {
        display: flex;
        flex-direction: column;
        gap: 0.25rem;
      }

      .plan-change-row {
        color: var(--scion-text);
      }

      .plan-change-label {
        font-weight: 600;
      }

      .plan-list {
        margin: 0;
        padding-left: 1.125rem;
        display: flex;
        flex-direction: column;
        gap: 0.2rem;
        color: var(--scion-text);
      }

      .plan-key-code {
        font-family: var(--scion-font-mono);
        font-size: 0.85em;
        color: var(--scion-text-secondary);
      }

      .plan-skip-reason {
        color: var(--scion-text-secondary);
      }

      .plan-warnings {
        margin-top: 0.25rem;
      }

      .dialog-footer {
        display: flex;
        justify-content: flex-end;
        gap: var(--sl-spacing-x-small);
      }
    `,
  ];

  protected override willUpdate(changed: Map<string, unknown>): void {
    if (changed.has('open') && this.open) {
      this.selectedMode = 'now';
      this.customInstructions = '';
    }
    if ((!this.prepareAvailable || this.hidePrepare) && this.selectedMode === 'prepare') {
      this.selectedMode = 'now';
    }
  }

  private isOwnDialogEvent(e: Event): boolean {
    const dialog = this.shadowRoot?.querySelector('sl-dialog');
    return dialog !== null && e.composedPath()[0] === dialog;
  }

  private handleRequestClose = (e: Event): void => {
    if (!this.isOwnDialogEvent(e)) return;
    if (this.busy) {
      e.preventDefault();
      return;
    }
    this.emitCancel();
  };

  private handleHide = (e: Event): void => {
    if (!this.isOwnDialogEvent(e)) return;
    if (this.open && !this.busy) {
      this.emitCancel();
    }
  };

  private handleCancel = (): void => {
    if (this.busy) return;
    this.emitCancel();
  };

  private emitCancel(): void {
    this.dispatchEvent(
      new CustomEvent('reincarnate-cancel', {
        bubbles: true,
        composed: true,
      })
    );
  }

  private handleRadioChange(e: Event): void {
    if (e.target !== e.currentTarget) return;
    const val = (e.target as HTMLElement & { value?: string }).value;
    if (val === 'now' || (val === 'prepare' && this.prepareAvailable)) {
      this.selectedMode = val;
    }
  }

  private handleCustomInstructionsInput = (e: Event): void => {
    this.customInstructions = (e.target as HTMLElement & { value?: string }).value ?? '';
  };

  private selectMode(mode: ReincarnateChoiceMode): void {
    if (this.busy) return;
    if (mode === 'prepare' && !this.prepareAvailable) return;
    this.selectedMode = mode;
  }

  private handleConfirm = (): void => {
    if (this.busy || this.planLoading) return;
    const mode: ReincarnateChoiceMode = this.hidePrepare ? 'now' : this.selectedMode;
    if (mode === 'prepare' && !this.prepareAvailable) return;
    const detail: ReincarnateChoiceDetail = { mode };
    if (mode === 'prepare' && this.customInstructions.trim()) {
      detail.customInstructions = this.customInstructions;
    }
    this.dispatchEvent(
      new CustomEvent<ReincarnateChoiceDetail>('reincarnate-choice', {
        detail,
        bubbles: true,
        composed: true,
      })
    );
  };

  private renderPlanSummary(): TemplateResult | typeof nothing {
    if (this.planLoading) {
      return html`
        <div class="plan-loading" data-testid="reincarnate-plan-loading">
          <sl-spinner></sl-spinner>
          <span>Checking reincarnation plan…</span>
        </div>
      `;
    }
    if (this.planError) {
      return html`
        <sl-alert variant="warning" open class="plan-error" data-testid="reincarnate-plan-error">
          <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
          Could not preview reincarnation plan: ${this.planError}
        </sl-alert>
      `;
    }
    const plan = this.plan;
    if (!plan) return nothing;

    const hasRole = Boolean(plan.role && (plan.role.old || plan.role.new));
    const hasSA = Boolean(
      plan.serviceAccount && (plan.serviceAccount.old || plan.serviceAccount.new)
    );
    const applied = plan.pendingApplied ?? [];
    const skipped = plan.pendingSkipped ?? [];
    const warnings = plan.warnings ?? [];
    if (
      !hasRole &&
      !hasSA &&
      applied.length === 0 &&
      skipped.length === 0 &&
      warnings.length === 0
    ) {
      return nothing;
    }

    return html`
      <div class="plan-summary" data-testid="reincarnate-plan">
        ${hasRole || hasSA
          ? html`
              <div class="plan-changes">
                ${hasRole
                  ? html`<div class="plan-change-row" data-testid="reincarnate-plan-role">
                      <span class="plan-change-label">Agent role:</span>
                      ${plan.role!.old || '—'} → ${plan.role!.new || '—'}
                    </div>`
                  : nothing}
                ${hasSA
                  ? html`<div
                      class="plan-change-row"
                      data-testid="reincarnate-plan-service-account"
                    >
                      <span class="plan-change-label">GCP Identity:</span>
                      ${plan.serviceAccount!.old || '—'} → ${plan.serviceAccount!.new || '—'}
                    </div>`
                  : nothing}
              </div>
            `
          : nothing}
        ${applied.length > 0
          ? html`
              <div data-testid="reincarnate-plan-applied">
                <div class="plan-section-title">Held edits to apply</div>
                <ul class="plan-list">
                  ${applied.map(
                    (key) =>
                      html`<li data-key=${key}>
                        ${fieldLabel(key)} <span class="plan-key-code">(${key})</span>
                      </li>`
                  )}
                </ul>
              </div>
            `
          : nothing}
        ${skipped.length > 0
          ? html`
              <div data-testid="reincarnate-plan-skipped">
                <div class="plan-section-title">Skipped held edits</div>
                <ul class="plan-list">
                  ${skipped.map(
                    (item) =>
                      html`<li data-key=${item.key}>
                        ${fieldLabel(item.key)} <span class="plan-key-code">(${item.key})</span>:
                        <span class="plan-skip-reason">${item.reason}</span>
                      </li>`
                  )}
                </ul>
              </div>
            `
          : nothing}
        ${warnings.length > 0
          ? html`
              <sl-alert
                variant="warning"
                open
                class="plan-warnings"
                data-testid="reincarnate-plan-warnings"
              >
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${warnings.map((w) => html`<div>${w}</div>`)}
              </sl-alert>
            `
          : nothing}
      </div>
    `;
  }

  override render() {
    const label = this.agentName ? `Reincarnate ${this.agentName}` : 'Reincarnate agent';
    const prepareDisabled = !this.prepareAvailable || this.busy;
    const confirmDisabled =
      this.busy ||
      this.planLoading ||
      (!this.hidePrepare && this.selectedMode === 'prepare' && !this.prepareAvailable);

    return html`
      <sl-dialog
        label=${label}
        ?open=${this.open}
        @sl-request-close=${this.handleRequestClose}
        @sl-hide=${this.handleHide}
      >
        ${this.hidePrepare
          ? html`<p class="confirm-message" data-testid="reincarnate-confirm-message">
              ${REINCARNATE_CONFIRM_MESSAGE}
            </p>`
          : html`
              <sl-radio-group
                label="Reincarnation method"
                name="reincarnate-mode"
                .value=${this.selectedMode}
                @sl-change=${this.handleRadioChange}
              >
                <div class="options">
                  <div
                    class="option-card ${this.selectedMode === 'now' ? 'selected' : ''}"
                    @click=${() => this.selectMode('now')}
                  >
                    <sl-radio value="now" data-testid="reincarnate-now" ?disabled=${this.busy}>
                      <div class="option-title">Reincarnate now</div>
                      <div class="option-desc">${REINCARNATE_CONFIRM_MESSAGE}</div>
                    </sl-radio>
                  </div>

                  <div
                    class="option-card ${this.selectedMode === 'prepare'
                      ? 'selected'
                      : ''} ${prepareDisabled ? 'disabled' : ''}"
                    @click=${() => this.selectMode('prepare')}
                  >
                    <sl-radio
                      value="prepare"
                      data-testid="reincarnate-prepare"
                      ?disabled=${prepareDisabled}
                    >
                      <div class="option-title">Ask the agent to prepare</div>
                      <div class="option-desc">
                        Send the agent a message asking it to commit its work, write a handoff, and
                        reincarnate itself.
                      </div>
                      ${!this.prepareAvailable && this.prepareUnavailableReason
                        ? html`<div class="option-reason" data-testid="reincarnate-prepare-reason">
                            ${this.prepareUnavailableReason}
                          </div>`
                        : nothing}
                    </sl-radio>
                  </div>
                </div>
              </sl-radio-group>

              ${this.selectedMode === 'prepare' && this.prepareAvailable
                ? html`
                    <div class="custom-instructions">
                      <sl-textarea
                        data-testid="reincarnate-custom-instructions"
                        label="Custom instructions (optional)"
                        help-text="Appended to the preparation message sent to the agent."
                        placeholder="e.g. Finish the current test run first, note open blockers in the handoff, or switch focus in the next generation."
                        rows="3"
                        resize="auto"
                        maxlength=${REINCARNATE_CUSTOM_INSTRUCTIONS_MAX_LENGTH}
                        .value=${this.customInstructions}
                        ?disabled=${this.busy}
                        @sl-input=${this.handleCustomInstructionsInput}
                      ></sl-textarea>
                    </div>
                  `
                : nothing}
            `}
        ${this.renderPlanSummary()}

        <div slot="footer" class="dialog-footer">
          <sl-button
            variant="default"
            data-testid="reincarnate-cancel"
            ?disabled=${this.busy}
            @click=${this.handleCancel}
          >
            Cancel
          </sl-button>
          <sl-button
            variant="primary"
            data-testid="reincarnate-confirm"
            ?loading=${this.busy}
            ?disabled=${confirmDisabled}
            @click=${this.handleConfirm}
          >
            Reincarnate
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-reincarnate-dialog': ScionReincarnateDialog;
  }
}
