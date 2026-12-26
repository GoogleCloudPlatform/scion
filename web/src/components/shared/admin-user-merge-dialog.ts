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
 * Admin two-step Duplicate-User Merge dialog (`hub.multi_identity`, ptone/scion#12661).
 *
 * Step 1: Select Source (merged away / tombstoned) and Target (surviving) users,
 *         then call `POST /api/v1/admin/users/merge/preview`.
 * Step 2: Review counts, running-agent / federation blockers, admin promotion
 *         warning (`PQ4`), and conflict resolutions, then call
 *         `POST /api/v1/admin/users/merge/commit` with `previewHash`.
 */

import { LitElement, html, css, nothing, type PropertyValues, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch } from '../../client/api.js';
import type { AdminUser } from '../../shared/types.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from './dialog-keyboard.js';
import {
  mergeConflictKey,
  nonZeroMergeCounts,
  parseMultiIdentityApiError,
  type MergeCommitResponse,
  type MergePreviewResponse,
} from '../../shared/multi-identity-types.js';

@customElement('scion-admin-user-merge-dialog')
export class ScionAdminUserMergeDialog extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);

  @property({ type: Boolean })
  open = false;

  @property({ attribute: false })
  users: AdminUser[] = [];

  @property({ type: String })
  initialSourceUserId = '';

  @state() private _step: 'select' | 'preview' = 'select';
  @state() private _sourceUserId = '';
  @state() private _targetUserId = '';

  @state() private _previewLoading = false;
  @state() private _previewError: string | null = null;
  @state() private _preview: MergePreviewResponse | null = null;
  @state() private _conflictResolutions: Record<string, string> = {};

  @state() private _committing = false;
  @state() private _commitError: string | null = null;
  @state() private _stalePreview = false;

  static override styles = [
    keyboardSafeDialogStyles,
    css`
      :host {
        display: block;
      }

      .dialog-body {
        display: flex;
        flex-direction: column;
        gap: 1rem;
      }

      .dialog-description {
        margin: 0;
        font-size: 0.875rem;
        color: var(--scion-text-muted, #64748b);
        line-height: 1.5;
      }

      .merge-summary-grid {
        display: grid;
        grid-template-columns: repeat(auto-fit, minmax(12rem, 1fr));
        gap: 0.75rem;
      }

      .merge-account-box {
        padding: 0.75rem;
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius, 0.5rem);
        background: var(--scion-bg-subtle, #f8fafc);
      }

      .merge-account-label {
        font-size: 0.75rem;
        font-weight: 600;
        text-transform: uppercase;
        letter-spacing: 0.03em;
        color: var(--scion-text-muted, #64748b);
        margin-bottom: 0.25rem;
      }

      .merge-account-email {
        font-size: 0.875rem;
        font-weight: 600;
        color: var(--scion-text, #1e293b);
        word-break: break-word;
      }

      .merge-account-meta {
        font-size: 0.75rem;
        color: var(--scion-text-muted, #64748b);
        margin-top: 0.125rem;
      }

      .section-subheading {
        font-size: 0.8125rem;
        font-weight: 600;
        color: var(--scion-text, #1e293b);
        margin: 0 0 0.375rem 0;
      }

      .merge-counts-list {
        margin: 0;
        padding: 0;
        list-style: none;
        display: grid;
        grid-template-columns: repeat(auto-fit, minmax(12rem, 1fr));
        gap: 0.375rem 1rem;
        font-size: 0.8125rem;
      }

      .merge-counts-list li {
        display: flex;
        justify-content: space-between;
        gap: 0.5rem;
        padding: 0.25rem 0;
        border-bottom: 1px solid var(--scion-border-subtle, #f1f5f9);
      }

      .merge-count-warning {
        color: var(--scion-warning-text, #92400e);
        font-weight: 500;
      }

      .conflict-list {
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }

      .conflict-item {
        display: flex;
        flex-direction: column;
        gap: 0.375rem;
        padding: 0.625rem 0.75rem;
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius, 0.5rem);
      }

      .conflict-title {
        font-size: 0.8125rem;
        font-weight: 600;
        color: var(--scion-text, #1e293b);
      }

      .warning-list {
        margin: 0;
        padding-left: 1.25rem;
        font-size: 0.8125rem;
      }

      .blocker-ids {
        margin: 0.375rem 0 0 0;
        padding-left: 1.25rem;
        font-size: 0.75rem;
        font-family: var(--scion-font-mono, monospace);
      }
    `,
  ];

  protected override updated(changed: PropertyValues): void {
    if (changed.has('open') && this.open) {
      this._step = 'select';
      this._sourceUserId = this.initialSourceUserId || '';
      this._targetUserId = '';
      this._preview = null;
      this._previewError = null;
      this._commitError = null;
      this._stalePreview = false;
      this._conflictResolutions = {};
    }
  }

  private get _eligibleUsers(): AdminUser[] {
    return this.users.filter((u) => u.status === 'active' || u.status === 'invited');
  }

  private _emitClose(): void {
    if (this._previewLoading || this._committing) return;
    this.dispatchEvent(new CustomEvent('dialog-close', { bubbles: true, composed: true }));
  }

  private async _runPreview(): Promise<void> {
    if (!this._sourceUserId || !this._targetUserId) {
      this._previewError = 'Select both a source user and a target user.';
      return;
    }
    if (this._sourceUserId === this._targetUserId) {
      this._previewError = 'Source and target users must be different.';
      return;
    }

    const sourceId = this._sourceUserId;
    const targetId = this._targetUserId;
    const isCurrent = (): boolean =>
      this.open && this._sourceUserId === sourceId && this._targetUserId === targetId;

    this._previewLoading = true;
    this._previewError = null;
    this._commitError = null;
    this._stalePreview = false;
    try {
      const res = await apiFetch('/api/v1/admin/users/merge/preview', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          sourceUserId: sourceId,
          targetUserId: targetId,
        }),
      });
      if (!res.ok) {
        const parsed = await parseMultiIdentityApiError(res, 'Failed to generate merge preview');
        if (!isCurrent()) return;
        this._previewError = parsed.message;
        return;
      }
      const preview = (await res.json()) as MergePreviewResponse;
      if (!isCurrent()) return;
      this._preview = preview;
      const defaults: Record<string, string> = {};
      for (const c of preview.keyConflicts ?? []) {
        const k = mergeConflictKey(c);
        defaults[k] = preview.resolutionDefaults?.[k] || c.defaultResolution || 'keep_target';
      }
      this._conflictResolutions = defaults;
      this._step = 'preview';
    } catch {
      if (!isCurrent()) return;
      this._previewError = 'Failed to generate merge preview';
    } finally {
      if (isCurrent()) {
        this._previewLoading = false;
      }
    }
  }

  private async _runCommit(): Promise<void> {
    const preview = this._preview;
    if (!preview) return;
    this._committing = true;
    this._commitError = null;
    this._stalePreview = false;
    try {
      const res = await apiFetch('/api/v1/admin/users/merge/commit', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          sourceUserId: preview.source.id,
          targetUserId: preview.target.id,
          previewHash: preview.previewHash,
          conflictResolutions: this._conflictResolutions,
        }),
      });
      if (!res.ok) {
        const parsed = await parseMultiIdentityApiError(res, 'Failed to commit merge');
        if (parsed.code === 'stale_merge_preview') {
          this._stalePreview = true;
        }
        this._commitError = parsed.message;
        return;
      }
      const result = (await res.json()) as MergeCommitResponse;
      this.dispatchEvent(
        new CustomEvent('user-merged', {
          detail: {
            result,
            sourceEmail: preview.source.email,
            targetEmail: preview.target.email,
          },
          bubbles: true,
          composed: true,
        })
      );
    } catch {
      this._commitError = 'Failed to commit merge';
    } finally {
      this._committing = false;
    }
  }

  private _renderSelectStep(): TemplateResult {
    const eligible = this._eligibleUsers;
    return html`
      <p class="dialog-description">
        Consolidate a duplicate user profile into a surviving target profile. All linked identities,
        memberships, agents, projects, and conversations move to the target; the source account is
        tombstoned and its tokens and sessions are revoked.
      </p>

      <sl-select
        label="Source user (will be merged away)"
        placeholder="Select source user…"
        data-testid="merge-source-select"
        .value=${this._sourceUserId}
        ?disabled=${this._previewLoading}
        @sl-change=${(e: Event): void => {
          this._sourceUserId = (e.target as HTMLElement & { value: string }).value;
          this._previewError = null;
        }}
      >
        ${eligible.map(
          (u) => html`
            <sl-option value=${u.id}>
              ${u.displayName ? `${u.displayName} (${u.email})` : u.email} — ${u.role}
            </sl-option>
          `
        )}
      </sl-select>

      <sl-select
        label="Target user (surviving profile)"
        placeholder="Select target user…"
        data-testid="merge-target-select"
        .value=${this._targetUserId}
        ?disabled=${this._previewLoading}
        @sl-change=${(e: Event): void => {
          this._targetUserId = (e.target as HTMLElement & { value: string }).value;
          this._previewError = null;
        }}
      >
        ${eligible
          .filter((u) => u.id !== this._sourceUserId)
          .map(
            (u) => html`
              <sl-option value=${u.id}>
                ${u.displayName ? `${u.displayName} (${u.email})` : u.email} — ${u.role}
              </sl-option>
            `
          )}
      </sl-select>

      ${this._previewError
        ? html`
            <sl-alert variant="danger" open data-testid="admin-merge-preview-error">
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              ${this._previewError}
            </sl-alert>
          `
        : nothing}
    `;
  }

  private _renderPreviewStep(preview: MergePreviewResponse): TemplateResult {
    const runningAgents = preview.runningAgentIds ?? [];
    const hasRunningAgents = runningAgents.length > 0;
    const counts = nonZeroMergeCounts(preview.countsByCategory);

    return html`
      <div class="merge-summary-grid">
        <div class="merge-account-box">
          <div class="merge-account-label">Source (Merged Away)</div>
          <div class="merge-account-email">${preview.source.email}</div>
          <div class="merge-account-meta">
            Role: ${preview.source.role} · Status: ${preview.source.status}
          </div>
        </div>
        <div class="merge-account-box">
          <div class="merge-account-label">Target (Surviving Profile)</div>
          <div class="merge-account-email">${preview.target.email}</div>
          <div class="merge-account-meta">
            Role: ${preview.target.role} · Status: ${preview.target.status}
          </div>
        </div>
      </div>

      ${preview.adminPromotionExpected
        ? html`
            <sl-alert variant="warning" open data-testid="admin-promotion-warning">
              <sl-icon slot="icon" name="shield-exclamation"></sl-icon>
              <strong>Admin promotion warning:</strong> Committing this merge will promote
              <strong>${preview.target.email}</strong> to Hub <strong>Admin</strong> because the
              source account holds a verified admin email identity.
            </sl-alert>
          `
        : nothing}
      ${hasRunningAgents
        ? html`
            <sl-alert variant="danger" open data-testid="admin-merge-running-agents-blocker">
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              <strong>Merge blocked:</strong> Source user owns ${runningAgents.length} running
              ${runningAgents.length === 1 ? 'agent' : 'agents'}. Stop them before committing.
              <ul class="blocker-ids">
                ${runningAgents.map((id) => html`<li>${id}</li>`)}
              </ul>
            </sl-alert>
          `
        : nothing}
      ${counts.length > 0
        ? html`
            <div>
              <h3 class="section-subheading">Entities affected</h3>
              <ul class="merge-counts-list">
                ${counts.map(
                  (item) => html`
                    <li class=${item.highlight === 'warning' ? 'merge-count-warning' : ''}>
                      <span>${item.label}</span>
                      <strong>${item.count}</strong>
                    </li>
                  `
                )}
              </ul>
            </div>
          `
        : html`<p class="dialog-description">
            No owned entities to transfer besides linked identities.
          </p>`}
      ${preview.singleRowConflicts && preview.singleRowConflicts.length > 0
        ? html`
            <sl-alert variant="warning" open>
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              <ul class="warning-list">
                ${preview.singleRowConflicts.map(
                  (c) => html`<li><strong>${c.table}:</strong> ${c.warning}</li>`
                )}
              </ul>
            </sl-alert>
          `
        : nothing}
      ${preview.keyConflicts && preview.keyConflicts.length > 0
        ? html`
            <div>
              <h3 class="section-subheading">Resource name conflicts</h3>
              <div class="conflict-list">
                ${preview.keyConflicts.map((c) => {
                  const k = mergeConflictKey(c);
                  const val = this._conflictResolutions[k] || c.defaultResolution || 'keep_target';
                  return html`
                    <div class="conflict-item" data-testid="admin-merge-conflict-item">
                      <span class="conflict-title">${c.category}: <code>${c.key}</code></span>
                      <sl-select
                        size="small"
                        label="Resolution for ${c.category} ${c.key}"
                        data-testid="conflict-resolution-select"
                        .value=${val}
                        ?disabled=${this._committing}
                        @sl-change=${(e: Event): void => {
                          const next = (e.target as HTMLElement & { value: string }).value;
                          this._conflictResolutions = { ...this._conflictResolutions, [k]: next };
                        }}
                      >
                        <sl-option value="keep_target">Keep target's item (drop source)</sl-option>
                        <sl-option value="rename_source">Keep both (rename source item)</sl-option>
                      </sl-select>
                    </div>
                  `;
                })}
              </div>
            </div>
          `
        : nothing}
      ${this._commitError
        ? html`
            <sl-alert variant="danger" open data-testid="admin-merge-commit-error">
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              ${this._commitError}
            </sl-alert>
          `
        : nothing}
    `;
  }

  override render(): TemplateResult | typeof nothing {
    if (!this.open) return nothing;
    const isPreview = this._step === 'preview' && this._preview !== null;
    const hasRunningAgents = (this._preview?.runningAgentIds?.length ?? 0) > 0;

    return html`
      <sl-dialog
        label=${isPreview ? 'Review & Commit User Merge' : 'Merge Duplicate Users'}
        open
        style="--width: 44rem;"
        data-testid="admin-user-merge-dialog"
        @sl-request-close=${(e: Event): void => {
          if (e.target !== e.currentTarget) return;
          if (this._previewLoading || this._committing) {
            e.preventDefault();
            return;
          }
          this._emitClose();
        }}
      >
        <div class="dialog-body">
          ${isPreview && this._preview
            ? this._renderPreviewStep(this._preview)
            : this._renderSelectStep()}
        </div>

        ${isPreview
          ? html`
              <sl-button
                slot="footer"
                variant="default"
                ?disabled=${this._committing || this._previewLoading}
                @click=${(): void => {
                  this._step = 'select';
                  this._commitError = null;
                  this._stalePreview = false;
                }}
              >
                Back
              </sl-button>
              ${this._stalePreview
                ? html`
                    <sl-button
                      slot="footer"
                      variant="default"
                      data-testid="admin-merge-refresh-preview-btn"
                      ?loading=${this._previewLoading}
                      @click=${(): void => {
                        void this._runPreview();
                      }}
                    >
                      Refresh Preview
                    </sl-button>
                  `
                : nothing}
              <sl-button
                slot="footer"
                variant="danger"
                data-testid="admin-merge-commit-btn"
                ?loading=${this._committing}
                ?disabled=${this._committing || hasRunningAgents || this._stalePreview}
                @click=${(): void => {
                  void this._runCommit();
                }}
              >
                Commit Merge
              </sl-button>
            `
          : html`
              <sl-button
                slot="footer"
                variant="default"
                ?disabled=${this._previewLoading}
                @click=${(): void => this._emitClose()}
              >
                Cancel
              </sl-button>
              <sl-button
                slot="footer"
                variant="primary"
                data-testid="admin-merge-preview-btn"
                ?loading=${this._previewLoading}
                ?disabled=${this._previewLoading ||
                !this._sourceUserId ||
                !this._targetUserId ||
                this._sourceUserId === this._targetUserId}
                @click=${(): void => {
                  void this._runPreview();
                }}
              >
                Preview Merge
              </sl-button>
            `}
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-admin-user-merge-dialog': ScionAdminUserMergeDialog;
  }
}
