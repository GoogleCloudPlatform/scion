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
 * Upgrade / Rollback dry-run diff dialog (<scion-project-app-diff-dialog>).
 *
 * Previews an UpgradePlan from POST /api/v1/projects/{id}/app/upgrade or
 * /app/rollback (dryRun: true), enforces executable-change acknowledgement
 * (design-app.md §4.4, §4.10 A1), displays affected-agent restart guidance
 * (§4.6), and submits with CAS expectedRevision + expectedDigest.
 */

import { LitElement, html, css, nothing, type PropertyValues, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import {
  attachProjectApp,
  rollbackProjectApp,
  shortCommit,
  upgradeProjectApp,
  type AppBindingHistoryEntry,
  type ExecChange,
  type ItemChange,
  type ProjectAppAttachRequest,
  type ProjectAppBinding,
  type ProjectAppUpgradeResponse,
  type SettingMerge,
  type UpgradePlan,
} from '../../client/project-app.js';
import { shortDigest, validateBundleSlug } from '../../client/project-bundle.js';
import { showToast } from '../../utils/toast.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from './dialog-keyboard.js';

export type AppDiffMode = 'upgrade' | 'rollback' | 'attach';

@customElement('scion-project-app-diff-dialog')
export class ScionProjectAppDiffDialog extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);

  @property({ type: Boolean }) open = false;
  @property({ type: String }) mode: AppDiffMode = 'upgrade';
  @property({ type: String }) projectId = '';
  @property({ attribute: false }) binding: ProjectAppBinding | null = null;

  @state() private targetRef = '';
  @state() private attachRepoUrl = '';
  @state() private attachRef = '';
  @state() private attachSubPath = '';
  @state() private selectedDigest = '';
  @state() private loading = false;
  @state() private applying = false;
  @state() private error: string | null = null;
  @state() private dryRunResult: ProjectAppUpgradeResponse | null = null;
  @state() private acknowledged = false;
  @state() private conflictActions: Record<string, string> = {};
  @state() private renameInputs: Record<string, string> = {};
  @state() private renameErrors: Record<string, string | null> = {};

  private planGeneration = 0;

  static override styles = [
    keyboardSafeDialogStyles,
    css`
      :host {
        display: contents;
      }

      sl-dialog::part(panel) {
        width: min(860px, 94vw);
        max-width: 94vw;
      }

      sl-dialog::part(body) {
        padding-top: 0.75rem;
      }

      .body-stack {
        display: flex;
        flex-direction: column;
        gap: 0.875rem;
      }

      .section-box {
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        padding: 0.875rem 1rem;
        background: var(--scion-surface);
      }

      .section-box.subtle {
        background: var(--scion-bg-subtle);
      }

      .section-box.info {
        border-color: var(--scion-primary-200);
        background: var(--scion-primary-tint);
      }

      .section-box.warning {
        border-color: var(--scion-warning-border);
        background: var(--scion-warning-bg);
      }

      .section-box.danger {
        border-color: var(--scion-error-border);
        background: var(--scion-error-bg);
      }

      .section-head {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.75rem;
        flex-wrap: wrap;
        margin-bottom: 0.625rem;
      }

      .section-title {
        display: inline-flex;
        align-items: center;
        gap: 0.4rem;
        font-size: var(--scion-font-size-sm);
        font-weight: 700;
        color: var(--scion-text);
      }

      .section-title.danger {
        color: var(--scion-error-text);
      }

      .section-title.warning {
        color: var(--scion-warning-text);
      }

      .section-sub {
        font-size: var(--scion-font-size-xs);
        color: var(--scion-text-muted);
      }

      .controls-row {
        display: flex;
        align-items: flex-end;
        gap: 0.75rem;
        flex-wrap: wrap;
      }

      .controls-row sl-input {
        flex: 1 1 220px;
      }

      .snapshot-bar {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        flex-wrap: wrap;
        font-size: var(--scion-font-size-xs);
        margin-top: 0.5rem;
      }

      .mono {
        font-family: var(--scion-font-mono);
        font-size: var(--scion-font-size-xs);
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius-sm);
        padding: 0.0625rem 0.375rem;
        color: var(--scion-text);
      }

      .notice-row {
        display: flex;
        align-items: flex-start;
        gap: 0.625rem;
        font-size: var(--scion-font-size-xs);
        color: var(--scion-text);
        line-height: 1.5;
      }

      .notice-row sl-icon {
        font-size: 1rem;
        flex-shrink: 0;
        margin-top: 0.1rem;
        color: var(--scion-primary-600);
      }

      .history-list {
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
      }

      .history-option {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.75rem;
        padding: 0.625rem 0.75rem;
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        background: var(--scion-surface);
        cursor: pointer;
        text-align: left;
        width: 100%;
        font: inherit;
        color: inherit;
      }

      .history-option.selected {
        border-color: var(--scion-primary);
        background: var(--scion-primary-tint);
      }

      .history-main {
        display: flex;
        flex-direction: column;
        gap: 0.2rem;
        min-width: 0;
      }

      .history-top {
        display: flex;
        align-items: center;
        gap: 0.45rem;
        flex-wrap: wrap;
        font-size: var(--scion-font-size-sm);
      }

      .history-meta {
        font-size: var(--scion-font-size-xs);
        color: var(--scion-text-muted);
      }

      table.diff-table {
        width: 100%;
        border-collapse: collapse;
        font-size: var(--scion-font-size-xs);
      }

      table.diff-table th {
        text-align: left;
        font-size: 0.7rem;
        font-weight: 700;
        text-transform: uppercase;
        letter-spacing: 0.04em;
        color: var(--scion-text-muted);
        padding: 0.45rem 0.6rem;
        border-bottom: 1px solid var(--scion-border);
        background: var(--scion-bg-subtle);
      }

      table.diff-table td {
        padding: 0.5rem 0.6rem;
        border-bottom: 1px solid var(--scion-border-subtle);
        vertical-align: middle;
      }

      table.diff-table tr:last-child td {
        border-bottom: none;
      }

      .badge-group {
        display: inline-flex;
        align-items: center;
        gap: 0.35rem;
        flex-wrap: wrap;
      }

      .exec-list {
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
        margin-bottom: 0.625rem;
      }

      .exec-item {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.75rem;
        flex-wrap: wrap;
        padding: 0.5rem 0.75rem;
        border-radius: var(--scion-radius);
        border: 1px solid var(--scion-error-border);
        background: var(--scion-surface);
        font-size: var(--scion-font-size-xs);
      }

      .exec-item-main {
        display: flex;
        align-items: center;
        gap: 0.45rem;
        flex-wrap: wrap;
      }

      .ack-box {
        padding: 0.65rem 0.75rem;
        border-radius: var(--scion-radius);
        border: 1px solid var(--scion-error-border);
        background: var(--scion-surface);
        margin-top: 0.5rem;
      }

      .ack-box.checked {
        border-color: var(--scion-success-border);
        background: var(--scion-success-bg);
      }

      .ack-hint {
        font-size: var(--scion-font-size-xs);
        color: var(--scion-error-text);
        margin: 0.25rem 0 0 1.65rem;
      }

      .ack-box.checked .ack-hint {
        color: var(--scion-success-text);
      }

      .req-grid {
        display: grid;
        grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
        gap: 0.625rem;
      }

      .req-card {
        background: var(--scion-surface);
        border: 1px solid var(--scion-warning-border);
        border-radius: var(--scion-radius);
        padding: 0.5rem 0.75rem;
        font-size: var(--scion-font-size-xs);
      }

      .conflict-row {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.75rem;
        flex-wrap: wrap;
        background: var(--scion-surface);
        border: 1px solid var(--scion-warning-border);
        border-radius: var(--scion-radius);
        padding: 0.625rem 0.75rem;
        margin-bottom: 0.5rem;
      }

      .conflict-row:last-child {
        margin-bottom: 0;
      }

      .loading-box {
        display: flex;
        align-items: center;
        justify-content: center;
        gap: 0.625rem;
        padding: 2rem 1rem;
        color: var(--scion-text-muted);
        font-size: var(--scion-font-size-sm);
      }

      .footer-bar {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.75rem;
        flex-wrap: wrap;
        width: 100%;
      }

      .footer-right {
        display: flex;
        align-items: center;
        gap: 0.75rem;
        flex-wrap: wrap;
      }

      .block-reason {
        font-size: var(--scion-font-size-xs);
        font-weight: 600;
        color: var(--scion-error-text);
      }
    `,
  ];

  protected override updated(changed: PropertyValues): void {
    if (changed.has('open') && this.open) {
      this.initializeForOpen();
    } else if (changed.has('mode') && this.open) {
      this.initializeForOpen();
    }
  }

  private initializeForOpen(): void {
    this.error = null;
    this.dryRunResult = null;
    this.acknowledged = false;
    this.conflictActions = {};
    this.renameInputs = {};
    this.renameErrors = {};
    this.attachRepoUrl = '';
    this.attachRef = '';
    this.attachSubPath = '';
    this.targetRef = this.binding?.ref ?? '';
    this.selectedDigest = this.binding?.history?.[0]?.digest ?? '';
    if (this.mode !== 'attach') {
      void this.runDryRun();
    }
  }

  private invalidatePlan(): void {
    this.planGeneration++;
    this.loading = false;
    this.dryRunResult = null;
    this.acknowledged = false;
  }

  private get plan(): UpgradePlan | null {
    return this.dryRunResult?.plan ?? null;
  }

  private get requiresAcknowledgement(): boolean {
    return (this.plan?.executableChanges?.length ?? 0) > 0;
  }

  private get activeResolutions(): Record<string, string> | undefined {
    const out: Record<string, string> = {};
    if (this.mode === 'attach') {
      for (const [itemId, action] of Object.entries(this.conflictActions)) {
        if (action === 'adopt' || action === 'replace' || action === 'keep') {
          out[itemId] = action;
        } else if (action === 'rename') {
          const trimmed = (this.renameInputs[itemId] ?? '').trim();
          if (trimmed && !this.renameErrors[itemId]) {
            out[itemId] = `rename:${trimmed}`;
          }
        }
      }
      return Object.keys(out).length > 0 ? out : undefined;
    }
    for (const [itemId, val] of Object.entries(this.renameInputs)) {
      const trimmed = val.trim();
      if (trimmed && !this.renameErrors[itemId]) {
        out[itemId] = `rename:${trimmed}`;
      }
    }
    return Object.keys(out).length > 0 ? out : undefined;
  }

  private get applyBlockReason(): string | null {
    if (this.loading) return 'Loading plan…';
    if (!this.dryRunResult || !this.plan) return 'Preview plan first';
    if (this.dryRunResult.unchanged) return 'Already at target snapshot';
    if ((this.plan.violations?.length ?? 0) > 0) {
      return `Resolve ${this.plan.violations!.length} violation(s) before applying`;
    }
    const conflicts = this.plan.conflicts ?? [];
    if (conflicts.length > 0) {
      if (this.mode === 'attach') {
        return 'Resolve all conflicts and re-preview before applying';
      }
      for (const c of conflicts) {
        const val = (this.renameInputs[c.itemId] ?? '').trim();
        if (!val || this.renameErrors[c.itemId]) {
          return 'Resolve all slug conflicts with a valid rename';
        }
      }
    }
    if (this.requiresAcknowledgement && !this.acknowledged) {
      return 'Acknowledge executable changes to apply';
    }
    return null;
  }

  private async runDryRun(): Promise<void> {
    if (!this.projectId) return;
    if (this.mode !== 'attach' && !this.binding) return;
    if (this.mode === 'attach' && !this.attachRepoUrl.trim()) {
      this.error = 'Repository URL is required.';
      return;
    }
    if (this.mode === 'rollback' && !this.selectedDigest) {
      this.error = 'No retained snapshot available for rollback.';
      return;
    }

    const gen = ++this.planGeneration;
    this.loading = true;
    this.error = null;
    this.acknowledged = false;

    try {
      let res: ProjectAppUpgradeResponse;
      if (this.mode === 'attach') {
        const req: ProjectAppAttachRequest = {
          sourceUrl: this.attachRepoUrl.trim(),
          dryRun: true,
        };
        const trimmedRef = this.attachRef.trim();
        if (trimmedRef) req.ref = trimmedRef;
        const trimmedSub = this.attachSubPath.trim();
        if (trimmedSub) req.subPath = trimmedSub;
        const resolutions = this.activeResolutions;
        if (resolutions) req.resolutions = resolutions;
        res = await attachProjectApp(this.projectId, req);
      } else if (this.mode === 'upgrade') {
        const req: Parameters<typeof upgradeProjectApp>[1] = {
          dryRun: true,
          expectedRevision: this.binding!.revision,
        };
        const trimmedRef = this.targetRef.trim();
        if (trimmedRef) req.ref = trimmedRef;
        const resolutions = this.activeResolutions;
        if (resolutions) req.resolutions = resolutions;
        res = await upgradeProjectApp(this.projectId, req);
      } else {
        res = await rollbackProjectApp(this.projectId, {
          toDigest: this.selectedDigest,
          dryRun: true,
          expectedRevision: this.binding!.revision,
        });
      }
      if (gen !== this.planGeneration) return;
      this.dryRunResult = res;
    } catch (err) {
      if (gen !== this.planGeneration) return;
      this.error = err instanceof Error ? err.message : 'Failed to compute plan';
      if (this.error.includes('409') || this.error.toLowerCase().includes('revision')) {
        this.dispatchEvent(
          new CustomEvent('app-binding-stale', {
            bubbles: true,
            composed: true,
          })
        );
      }
    } finally {
      if (gen === this.planGeneration) {
        this.loading = false;
      }
    }
  }

  private async handleApply(): Promise<void> {
    if (!this.projectId || !this.dryRunResult || this.applyBlockReason) return;
    if (this.mode !== 'attach' && !this.binding) return;
    this.applying = true;
    this.error = null;

    try {
      let res: ProjectAppUpgradeResponse;
      if (this.mode === 'attach') {
        const req: ProjectAppAttachRequest = {
          sourceUrl: this.attachRepoUrl.trim(),
          dryRun: false,
          expectedDigest: this.dryRunResult.snapshotDigest,
          acknowledgeExecutableContent: this.requiresAcknowledgement ? this.acknowledged : false,
        };
        if (this.dryRunResult.sourceCommit) {
          req.expectedSourceCommit = this.dryRunResult.sourceCommit;
        }
        const trimmedRef = this.attachRef.trim();
        if (trimmedRef) req.ref = trimmedRef;
        const trimmedSub = this.attachSubPath.trim();
        if (trimmedSub) req.subPath = trimmedSub;
        const resolutions = this.activeResolutions;
        if (resolutions) req.resolutions = resolutions;
        res = await attachProjectApp(this.projectId, req);
      } else if (this.mode === 'upgrade') {
        const req: Parameters<typeof upgradeProjectApp>[1] = {
          dryRun: false,
          expectedRevision: this.binding!.revision,
          expectedDigest: this.dryRunResult.snapshotDigest,
          acknowledgeExecutableContent: this.requiresAcknowledgement ? this.acknowledged : false,
        };
        const trimmedRef = this.targetRef.trim();
        if (trimmedRef) req.ref = trimmedRef;
        const resolutions = this.activeResolutions;
        if (resolutions) req.resolutions = resolutions;
        res = await upgradeProjectApp(this.projectId, req);
      } else {
        res = await rollbackProjectApp(this.projectId, {
          toDigest: this.selectedDigest,
          dryRun: false,
          expectedRevision: this.binding!.revision,
          acknowledgeExecutableContent: this.requiresAcknowledgement ? this.acknowledged : false,
        });
      }

      const appLabel = res.binding?.name || this.binding?.name || 'Application';
      const targetLabel = res.plan?.to?.version || shortDigest(res.snapshotDigest);
      showToast(
        this.mode === 'attach'
          ? `Attached ${appLabel} (${targetLabel})`
          : this.mode === 'upgrade'
            ? `Upgraded ${appLabel} to ${targetLabel}`
            : `Rolled back ${appLabel} to ${targetLabel}`,
        'success'
      );

      this.dispatchEvent(
        new CustomEvent('app-binding-applied', {
          detail: { mode: this.mode, result: res },
          bubbles: true,
          composed: true,
        })
      );
      this.requestClose();
    } catch (err) {
      this.error = err instanceof Error ? err.message : `Failed to ${this.mode} application`;
      this.dispatchEvent(
        new CustomEvent('app-binding-stale', {
          bubbles: true,
          composed: true,
        })
      );
    } finally {
      this.applying = false;
    }
  }

  private requestClose(): void {
    this.dispatchEvent(
      new CustomEvent('close', {
        bubbles: true,
        composed: true,
      })
    );
  }

  private onDialogHide(e: Event): void {
    if (e.target !== e.currentTarget) return;
    this.requestClose();
  }

  private onSelectHistory(entry: AppBindingHistoryEntry): void {
    if (this.selectedDigest === entry.digest) return;
    this.selectedDigest = entry.digest;
    void this.runDryRun();
  }

  private onConflictActionChange(itemId: string, action: string): void {
    this.conflictActions = { ...this.conflictActions, [itemId]: action };
    if (this.mode === 'attach') {
      this.invalidatePlan();
    }
  }

  private onRenameInput(itemId: string, value: string): void {
    this.renameInputs = { ...this.renameInputs, [itemId]: value };
    this.renameErrors = { ...this.renameErrors, [itemId]: validateBundleSlug(value) };
    if (this.mode === 'attach') {
      this.invalidatePlan();
    }
  }

  private renderItemOpBadge(op: ItemChange['op']): TemplateResult {
    switch (op) {
      case 'add':
        return html`<sl-badge variant="success" pill>+ add</sl-badge>`;
      case 'adopt':
        return html`<sl-badge variant="primary" pill>= adopt</sl-badge>`;
      case 'replace':
        return html`<sl-badge variant="warning" pill>! replace</sl-badge>`;
      case 'keep':
        return html`<sl-badge variant="neutral" pill>keep</sl-badge>`;
      case 'update':
        return html`<sl-badge variant="primary" pill>~ update</sl-badge>`;
      case 'remove':
        return html`<sl-badge variant="danger" pill>- remove</sl-badge>`;
      default:
        return html`<sl-badge variant="neutral" pill>${op}</sl-badge>`;
    }
  }

  private renderMergeOutcome(m: SettingMerge): TemplateResult {
    if (m.outcome === 'keep-override') {
      return html`<sl-badge variant="warning" pill
        >keep-override (${m.effective || m.current})</sl-badge
      >`;
    }
    if (m.outcome === 'remove') {
      return html`<sl-badge variant="danger" pill>remove</sl-badge>`;
    }
    return html`<sl-badge variant="success" pill
      >follow &rarr; ${m.effective || m.newDefault}</sl-badge
    >`;
  }

  private renderPlanBody(plan: UpgradePlan): TemplateResult {
    const changedItems = (plan.items ?? []).filter((i) => i.op !== 'unchanged');
    const unchangedCount = (plan.items ?? []).length - changedItems.length;
    const merges: Array<{ label: string; merge: SettingMerge }> = [
      ...(plan.settings ?? []).map((merge) => ({ label: merge.key, merge })),
      ...(plan.envValues ?? []).map((merge) => ({ label: `ENV: ${merge.key}`, merge })),
    ];
    const execChanges = plan.executableChanges ?? [];
    const affected = plan.affectedAgents ?? [];
    const reqs = plan.newRequirements ?? [];
    const conflicts = plan.conflicts ?? [];
    const violations = plan.violations ?? [];

    return html`
      ${this.dryRunResult?.unchanged
        ? html`
            <sl-alert variant="primary" open>
              <sl-icon slot="icon" name="check-circle"></sl-icon>
              Already running this snapshot (${shortDigest(plan.to.digest)}). No changes to apply.
            </sl-alert>
          `
        : nothing}
      ${affected.length > 0
        ? html`
            <div class="section-box info" data-affected-agents-notice>
              <div class="notice-row">
                <sl-icon name="info-circle"></sl-icon>
                <div>
                  <strong>
                    ${affected.length} ${affected.length === 1 ? 'agent' : 'agents'} affected
                  </strong>
                  (${affected
                    .slice(0, 4)
                    .map((id) => html`<span class="mono">${id}</span> `)}${affected.length > 4
                    ? `+${affected.length - 4} more`
                    : nothing}):
                  Running agents keep their current mounted snapshot until restarted. On restart,
                  they mount the new tools &amp; files while keeping their original template config
                  &mdash; use <strong>Reincarnate</strong> to also re-apply template changes.
                </div>
              </div>
            </div>
          `
        : nothing}
      ${violations.length > 0
        ? html`
            <div class="section-box danger" data-plan-violations>
              <div class="section-head">
                <div class="section-title danger">
                  <sl-icon name="x-circle"></sl-icon>
                  Blocking Violations (${violations.length})
                </div>
              </div>
              ${violations.map(
                (v) => html`
                  <div style="font-size: var(--scion-font-size-xs); margin-bottom: 0.25rem;">
                    <span class="mono">${v.code}</span> ${v.message}
                  </div>
                `
              )}
            </div>
          `
        : nothing}

      <div class="section-box" data-plan-items>
        <div class="section-head">
          <div class="section-title">Control-Plane Item Changes</div>
          <div class="badge-group">
            ${unchangedCount > 0
              ? html`<sl-badge variant="neutral" pill>${unchangedCount} unchanged</sl-badge>`
              : nothing}
          </div>
        </div>
        ${changedItems.length === 0
          ? html`<div class="section-sub">No control-plane resource changes.</div>`
          : html`
              <table class="diff-table">
                <thead>
                  <tr>
                    <th>Operation</th>
                    <th>Kind</th>
                    <th>Slug</th>
                  </tr>
                </thead>
                <tbody>
                  ${changedItems.map(
                    (item) => html`
                      <tr>
                        <td>${this.renderItemOpBadge(item.op)}</td>
                        <td>${item.kind}</td>
                        <td><span class="mono">${item.slug}</span></td>
                      </tr>
                    `
                  )}
                </tbody>
              </table>
            `}
      </div>

      ${merges.length > 0
        ? html`
            <div class="section-box" data-plan-settings-merge>
              <div class="section-head">
                <div class="section-title">Settings &amp; Env Three-Way Merge</div>
                <span class="section-sub">
                  Instance overrides are preserved; unmodified defaults follow the target snapshot
                </span>
              </div>
              <table class="diff-table">
                <thead>
                  <tr>
                    <th>Key</th>
                    <th>Old &rarr; New Default</th>
                    <th>Current</th>
                    <th>Outcome</th>
                  </tr>
                </thead>
                <tbody>
                  ${merges.map(
                    ({ label, merge }) => html`
                      <tr>
                        <td><span class="mono">${label}</span></td>
                        <td>${merge.oldDefault ?? '—'} &rarr; ${merge.newDefault ?? '—'}</td>
                        <td>${merge.current ?? '—'}</td>
                        <td>${this.renderMergeOutcome(merge)}</td>
                      </tr>
                    `
                  )}
                </tbody>
              </table>
            </div>
          `
        : nothing}
      ${reqs.length > 0
        ? html`
            <div class="section-box warning" data-plan-new-requirements>
              <div class="section-head">
                <div class="section-title warning">
                  <sl-icon name="exclamation-triangle"></sl-icon>
                  New Requirements (${reqs.length})
                </div>
                <span class="section-sub">Shown in the post-upgrade setup checklist</span>
              </div>
              <div class="req-grid">
                ${reqs.map(
                  (r) => html`
                    <div class="req-card">
                      <div><strong>${r.kind}</strong> <span class="mono">${r.key}</span></div>
                      ${r.description
                        ? html`<div class="section-sub">${r.description}</div>`
                        : nothing}
                    </div>
                  `
                )}
              </div>
            </div>
          `
        : nothing}
      ${conflicts.length > 0
        ? html`
            <div class="section-box warning" data-plan-conflicts>
              <div class="section-head">
                <div class="section-title warning">
                  <sl-icon name="exclamation-triangle"></sl-icon>
                  Resource Conflicts (${conflicts.length})
                </div>
                <span class="section-sub">
                  ${this.mode === 'attach'
                    ? 'Choose how to resolve each conflict, then click Re-preview'
                    : 'Rename app items to avoid overwriting user-owned rows'}
                </span>
              </div>
              ${conflicts.map((c) => {
                if (this.mode !== 'attach') {
                  return html`
                    <div class="conflict-row">
                      <div>
                        <div class="mono">${c.itemId}</div>
                        <div class="section-sub">${c.reason}</div>
                      </div>
                      <sl-input
                        size="small"
                        label="Rename to"
                        placeholder="${c.slug}-app"
                        .value=${this.renameInputs[c.itemId] ?? ''}
                        help-text=${this.renameErrors[c.itemId] ?? ''}
                        @sl-input=${(e: Event) =>
                          this.onRenameInput(
                            c.itemId,
                            (e.target as HTMLElement & { value: string }).value
                          )}
                      ></sl-input>
                    </div>
                  `;
                }
                const opts = c.options?.length ? c.options : ['replace', 'keep', 'rename'];
                const selectedAction = this.conflictActions[c.itemId] ?? '';
                return html`
                  <div class="conflict-row" data-conflict-item=${c.itemId}>
                    <div>
                      <div class="mono">${c.itemId}</div>
                      <div class="section-sub">${c.reason}</div>
                    </div>
                    <div class="controls-row">
                      <sl-select
                        size="small"
                        label="Resolution"
                        placeholder="Select action"
                        .value=${selectedAction}
                        data-conflict-select=${c.itemId}
                        @sl-change=${(e: Event) =>
                          this.onConflictActionChange(
                            c.itemId,
                            (e.target as HTMLElement & { value: string }).value
                          )}
                      >
                        ${opts.map((opt) => html`<sl-option value=${opt}>${opt}</sl-option>`)}
                      </sl-select>
                      ${selectedAction === 'rename'
                        ? html`
                            <sl-input
                              size="small"
                              label="Rename to"
                              placeholder="${c.slug}-app"
                              .value=${this.renameInputs[c.itemId] ?? ''}
                              help-text=${this.renameErrors[c.itemId] ?? ''}
                              data-conflict-rename=${c.itemId}
                              @sl-input=${(e: Event) =>
                                this.onRenameInput(
                                  c.itemId,
                                  (e.target as HTMLElement & { value: string }).value
                                )}
                            ></sl-input>
                          `
                        : nothing}
                    </div>
                  </div>
                `;
              })}
              ${this.mode === 'attach'
                ? html`
                    <div style="margin-top: 0.5rem;">
                      <sl-button
                        size="small"
                        ?loading=${this.loading}
                        @click=${() => void this.runDryRun()}
                        data-repreview-attach-btn
                      >
                        Re-preview
                      </sl-button>
                    </div>
                  `
                : nothing}
            </div>
          `
        : nothing}
      ${execChanges.length > 0
        ? html`
            <div class="section-box danger" data-executable-changes-section>
              <div class="section-head">
                <div class="section-title danger">
                  <sl-icon name="shield-exclamation"></sl-icon>
                  Executable Content Changes (${execChanges.length})
                </div>
                <sl-badge variant=${this.acknowledged ? 'success' : 'danger'} pill>
                  ${this.acknowledged ? 'Acknowledged' : 'Re-acknowledgement required'}
                </sl-badge>
              </div>
              <div class="exec-list">
                ${execChanges.map(
                  (ec: ExecChange) => html`
                    <div class="exec-item">
                      <div class="exec-item-main">
                        ${this.renderItemOpBadge(ec.op)}
                        <span class="mono">${ec.target}</span>
                        <span>${ec.summary}</span>
                      </div>
                      <div class="badge-group">
                        <sl-badge variant="neutral" pill>${ec.kind}</sl-badge>
                        ${ec.hasBinary
                          ? html`<sl-badge variant="danger" pill>Binary (ELF/Mach-O)</sl-badge>`
                          : nothing}
                      </div>
                    </div>
                  `
                )}
              </div>
              ${(plan.shadowed?.length ?? 0) > 0
                ? html`
                    <div class="section-sub" style="margin-bottom: 0.5rem;">
                      <strong>PATH info:</strong> <code>bin/</code> is appended via
                      <code>SCION_APPEND_PATH</code>. Shadowed by image PATH:
                      ${plan.shadowed!.map((s) => html`<span class="mono">${s}</span> `)}
                    </div>
                  `
                : nothing}
              <div class="ack-box ${this.acknowledged ? 'checked' : ''}">
                <sl-checkbox
                  data-exec-ack-checkbox
                  ?checked=${this.acknowledged}
                  @sl-change=${(e: Event) => {
                    this.acknowledged = (e.target as HTMLElement & { checked: boolean }).checked;
                  }}
                >
                  I have reviewed the executable content changes (hooks, bin/, scripts/) for this
                  ${this.mode}
                </sl-checkbox>
                <div class="ack-hint">
                  Required before applying (<code>acknowledgeExecutableContent: true</code>).
                </div>
              </div>
            </div>
          `
        : nothing}
    `;
  }

  override render() {
    const appName = this.binding?.name ?? 'Application';
    const title =
      this.mode === 'attach'
        ? 'Attach Application'
        : this.mode === 'upgrade'
          ? `Upgrade Application — ${appName}`
          : `Rollback Application — ${appName}`;
    const history = this.binding?.history ?? [];
    const blockReason = this.applyBlockReason;

    return html`
      <sl-dialog
        label=${title}
        ?open=${this.open}
        @sl-hide=${(e: Event) => this.onDialogHide(e)}
        data-app-diff-dialog
      >
        <div class="body-stack">
          ${this.mode === 'attach'
            ? html`
                <div class="section-box subtle" data-attach-source-form>
                  <div class="controls-row">
                    <sl-input
                      size="small"
                      label="Repository URL"
                      placeholder="https://github.com/org/my-scion-app"
                      .value=${this.attachRepoUrl}
                      @sl-input=${(e: Event) => {
                        this.attachRepoUrl = (e.target as HTMLElement & { value: string }).value;
                        this.invalidatePlan();
                      }}
                      data-attach-source-url-input
                    ></sl-input>
                    <sl-input
                      size="small"
                      label="Ref (optional)"
                      placeholder="main"
                      .value=${this.attachRef}
                      @sl-input=${(e: Event) => {
                        this.attachRef = (e.target as HTMLElement & { value: string }).value;
                        this.invalidatePlan();
                      }}
                      data-attach-ref-input
                    ></sl-input>
                    <sl-input
                      size="small"
                      label="Sub-path (optional)"
                      placeholder="apps/my-app"
                      .value=${this.attachSubPath}
                      @sl-input=${(e: Event) => {
                        this.attachSubPath = (e.target as HTMLElement & { value: string }).value;
                        this.invalidatePlan();
                      }}
                      data-attach-subpath-input
                    ></sl-input>
                    <sl-button
                      size="small"
                      variant="primary"
                      ?loading=${this.loading}
                      ?disabled=${!this.attachRepoUrl.trim()}
                      @click=${() => void this.runDryRun()}
                      data-preview-attach-btn
                    >
                      Preview Attach
                    </sl-button>
                  </div>
                  ${this.dryRunResult
                    ? html`
                        <div class="snapshot-bar">
                          <sl-badge variant="primary" pill>
                            ${this.plan?.to.version ||
                            shortDigest(this.dryRunResult.snapshotDigest)}
                            ${this.dryRunResult.sourceCommit
                              ? `· ${shortCommit(this.dryRunResult.sourceCommit)}`
                              : ''}
                          </sl-badge>
                          <span class="mono">${shortDigest(this.dryRunResult.snapshotDigest)}</span>
                        </div>
                      `
                    : nothing}
                </div>
              `
            : this.mode === 'upgrade'
              ? html`
                  <div class="section-box subtle">
                    <div class="controls-row">
                      <sl-input
                        size="small"
                        label="Target Ref"
                        placeholder=${this.binding?.ref || 'main'}
                        .value=${this.targetRef}
                        @sl-input=${(e: Event) => {
                          this.targetRef = (e.target as HTMLElement & { value: string }).value;
                          this.planGeneration++;
                          this.loading = false;
                          this.dryRunResult = null;
                          this.acknowledged = false;
                        }}
                        data-upgrade-ref-input
                      ></sl-input>
                      <sl-button
                        size="small"
                        ?loading=${this.loading}
                        @click=${() => void this.runDryRun()}
                        data-refresh-plan-btn
                      >
                        Refresh Plan
                      </sl-button>
                    </div>
                    ${this.plan
                      ? html`
                          <div class="snapshot-bar">
                            <sl-badge variant="neutral" pill>
                              ${this.plan.from.version || shortDigest(this.plan.from.digest)}
                              ${this.plan.from.commit
                                ? `· ${shortCommit(this.plan.from.commit)}`
                                : ''}
                            </sl-badge>
                            <span>&rarr;</span>
                            <sl-badge variant="primary" pill>
                              ${this.plan.to.version || shortDigest(this.plan.to.digest)}
                              ${this.plan.to.commit ? `· ${shortCommit(this.plan.to.commit)}` : ''}
                            </sl-badge>
                            <span class="mono">${shortDigest(this.plan.to.digest)}</span>
                          </div>
                        `
                      : nothing}
                  </div>
                `
              : html`
                  <div class="section-box subtle">
                    <div class="section-head">
                      <div class="section-title">Select Retained Snapshot Target</div>
                      <sl-badge variant="success" pill>No network fetch</sl-badge>
                    </div>
                    ${history.length === 0
                      ? html`<div class="section-sub">
                          No retained snapshots in binding history.
                        </div>`
                      : html`
                          <div class="history-list">
                            ${history.map(
                              (entry, idx) => html`
                                <button
                                  type="button"
                                  class="history-option ${this.selectedDigest === entry.digest
                                    ? 'selected'
                                    : ''}"
                                  aria-pressed=${this.selectedDigest === entry.digest
                                    ? 'true'
                                    : 'false'}
                                  data-history-digest=${entry.digest}
                                  @click=${() => this.onSelectHistory(entry)}
                                >
                                  <div class="history-main">
                                    <div class="history-top">
                                      <strong>${entry.version || shortDigest(entry.digest)}</strong>
                                      ${idx === 0
                                        ? html`<sl-badge variant="primary" pill>Previous</sl-badge>`
                                        : nothing}
                                      ${entry.commit
                                        ? html`<span class="mono"
                                            >${shortCommit(entry.commit)}</span
                                          >`
                                        : nothing}
                                      <span class="section-sub">${shortDigest(entry.digest)}</span>
                                    </div>
                                    <div class="history-meta">
                                      Applied
                                      ${entry.at}${entry.by ? ` by ${entry.by}` : ''}${entry.ref
                                        ? ` · ref ${entry.ref}`
                                        : ''}
                                    </div>
                                  </div>
                                  ${this.selectedDigest === entry.digest
                                    ? html`<sl-badge variant="primary" pill>Selected</sl-badge>`
                                    : nothing}
                                </button>
                              `
                            )}
                          </div>
                        `}
                  </div>
                `}
          ${this.error
            ? html`
                <sl-alert variant="danger" open>
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.error}
                </sl-alert>
              `
            : nothing}
          ${this.loading
            ? html`
                <div class="loading-box">
                  <sl-spinner></sl-spinner>
                  Computing dry-run ${this.mode} plan…
                </div>
              `
            : this.plan
              ? this.renderPlanBody(this.plan)
              : nothing}
        </div>

        <div slot="footer" class="footer-bar">
          <sl-button @click=${() => this.requestClose()}>Cancel</sl-button>
          <div class="footer-right">
            ${blockReason && !this.loading
              ? html`<span class="block-reason" data-apply-block-reason>${blockReason}</span>`
              : nothing}
            <sl-button
              variant="primary"
              ?disabled=${Boolean(blockReason) || this.applying}
              ?loading=${this.applying}
              @click=${() => void this.handleApply()}
              data-confirm-app-diff-btn
            >
              ${this.mode === 'attach'
                ? 'Attach Application'
                : this.mode === 'upgrade'
                  ? 'Apply Upgrade'
                  : 'Apply Rollback'}
            </sl-button>
          </div>
        </div>
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-project-app-diff-dialog': ScionProjectAppDiffDialog;
  }
}
