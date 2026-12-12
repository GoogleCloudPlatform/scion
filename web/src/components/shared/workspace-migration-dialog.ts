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
 * Dialog and progress stepper for in-place shared-to-clone-per-agent project
 * workspace migration (design §5, ptone/scion#10857).
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import type { Project } from '../../shared/types.js';
import {
  displayGitRemote,
  stripQueryAndFragment,
  trimRemote,
  validateGitRemote,
} from '../../client/git-remote.js';
import {
  DEFAULT_BRANCH,
  DEFAULT_PRESERVE_AS,
  WorkspaceMigrationBlockedError,
  describeWorkspaceMigrationError,
  dryRunWorkspaceMigration,
  getLatestWorkspaceMigration,
  isValidPreserveAsSlug,
  isWorkspaceMigrationActiveState,
  presentPreflightCheck,
  reincarnateWorkspaceMigration,
  startWorkspaceMigration,
  type ProjectWorkspaceMigration,
  type WorkspaceMigrationPreflightCheck,
  type WorkspaceMigrationReincarnateScope,
  type WorkspaceMigrationReincarnation,
} from '../../client/workspace-migration.js';
import { showToast } from '../../utils/toast.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from './dialog-keyboard.js';

export const WORKSPACE_MIGRATION_COMPLETED_EVENT = 'scion-workspace-migration-completed';
export const WORKSPACE_MIGRATION_UPDATED_EVENT = 'scion-workspace-migration-updated';

type DialogView = 'form' | 'progress';

interface StepDef {
  id: 'checking' | 'moving' | 'committing' | 'reincarnating' | 'done';
  label: string;
}

@customElement('scion-workspace-migration-dialog')
export class ScionWorkspaceMigrationDialog extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);

  @property({ attribute: false })
  project: Project | null = null;

  @property({ type: Number })
  runningAgentCount = 0;

  @property({ type: Number })
  totalAgentCount = 0;

  /** Polling interval in milliseconds while a migration is active (default 1000ms). */
  @property({ type: Number })
  pollIntervalMs = 1000;

  /** Debounce delay in milliseconds before re-running dryRun after input changes. */
  @property({ type: Number })
  dryRunDebounceMs = 350;

  @state()
  private open = false;

  @state()
  private view: DialogView = 'form';

  @state()
  private gitRemoteInput = '';

  @state()
  private branchInput = '';

  @state()
  private preserveAsInput = DEFAULT_PRESERVE_AS;

  @state()
  private showPreserveAsField = false;

  @state()
  private reincarnateScope: WorkspaceMigrationReincarnateScope = 'none';

  @state()
  private confirmed = false;

  @state()
  private preflightLoading = false;

  @state()
  private preflightRan = false;

  @state()
  private preflightError = '';

  @state()
  private preflightChecks: WorkspaceMigrationPreflightCheck[] = [];

  @state()
  private resolvedBranchHint = DEFAULT_BRANCH;

  @state()
  private submitting = false;

  @state()
  private submitError = '';

  @state()
  private migration: ProjectWorkspaceMigration | null = null;

  @state()
  private pollError = '';

  @state()
  private retryingReincarnate = false;

  private dryRunTimer: ReturnType<typeof setTimeout> | null = null;
  private dryRunAbort: AbortController | null = null;
  private dryRunSeq = 0;
  private pollTimer: ReturnType<typeof setTimeout> | null = null;
  private pollAbort: AbortController | null = null;
  private pollSeq = 0;
  private lastActiveStep: StepDef['id'] | null = null;

  static override styles = [
    keyboardSafeDialogStyles,
    css`
      :host {
        display: block;
      }

      sl-dialog::part(panel) {
        max-width: 38rem;
        width: 100%;
      }

      .dialog-body {
        display: flex;
        flex-direction: column;
        gap: 1rem;
      }

      .intro-text {
        margin: 0;
        font-size: 0.875rem;
        line-height: 1.5;
        color: var(--scion-text-secondary);
      }

      .intro-text strong,
      .intro-text code {
        color: var(--scion-text);
      }

      .intro-text code {
        font-family: var(--scion-font-mono);
        font-size: 0.8125rem;
        background: var(--scion-bg-subtle);
        padding: 0.1rem 0.3rem;
        border-radius: var(--scion-radius-sm);
      }

      .form-grid {
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }

      .field-error {
        margin: 0.25rem 0 0;
        font-size: 0.8125rem;
        color: var(--scion-danger-600);
      }

      .readonly-remote {
        display: flex;
        flex-direction: column;
        gap: 0.25rem;
      }

      .readonly-label {
        font-size: 0.875rem;
        font-weight: 500;
        color: var(--scion-text);
      }

      .readonly-value {
        font-family: var(--scion-font-mono);
        font-size: 0.875rem;
        padding: 0.5rem 0.75rem;
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        color: var(--scion-text);
        word-break: break-all;
      }

      .checks-section {
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
      }

      .checks-header {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.5rem;
      }

      .section-title {
        font-size: 0.875rem;
        font-weight: 600;
        color: var(--scion-text);
        margin: 0;
      }

      .checks-loading {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
        padding: 0.5rem 0.75rem;
        background: var(--scion-bg-subtle);
        border-radius: var(--scion-radius);
      }

      .checks-list {
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
        list-style: none;
        margin: 0;
        padding: 0;
      }

      .passed-checks-disclosure::part(base) {
        border-color: var(--scion-success-200);
        background: var(--scion-success-50);
        border-radius: var(--scion-radius);
      }

      .passed-checks-disclosure::part(header) {
        padding: 0.5rem 0.75rem;
        font-size: 0.8125rem;
        font-weight: 600;
        color: var(--scion-success-800);
      }

      .passed-checks-disclosure::part(content) {
        padding: 0 0.75rem 0.625rem;
      }

      .check-item {
        display: flex;
        align-items: flex-start;
        gap: 0.625rem;
        padding: 0.625rem 0.75rem;
        border-radius: var(--scion-radius);
        border: 1px solid var(--scion-border);
        font-size: 0.8125rem;
        line-height: 1.45;
      }

      .check-item.status-block {
        background: var(--scion-danger-50);
        border-color: var(--scion-danger-200);
        color: var(--scion-danger-800);
      }

      .check-item.status-warn {
        background: var(--scion-warning-50);
        border-color: var(--scion-warning-200);
        color: var(--scion-warning-800);
      }

      .check-item.status-ok {
        background: var(--scion-success-50);
        border-color: var(--scion-success-200);
        color: var(--scion-success-800);
      }

      .check-icon {
        flex-shrink: 0;
        font-size: 1rem;
        margin-top: 0.1rem;
      }

      .check-item.status-block .check-icon {
        color: var(--scion-danger-600);
      }

      .check-item.status-warn .check-icon {
        color: var(--scion-warning-600);
      }

      .check-item.status-ok .check-icon {
        color: var(--scion-success-600);
      }

      .check-content {
        display: flex;
        flex-direction: column;
        gap: 0.25rem;
        min-width: 0;
        flex: 1;
      }

      .check-title {
        font-weight: 600;
      }

      .check-detail {
        color: inherit;
        opacity: 0.9;
        word-break: break-word;
      }

      .check-agents {
        font-family: var(--scion-font-mono);
        font-size: 0.75rem;
      }

      .check-fix-links {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.5rem;
        margin-top: 0.25rem;
      }

      .check-fix-links a {
        color: var(--scion-primary-600);
        text-decoration: underline;
        font-weight: 500;
      }

      .agents-section {
        display: flex;
        flex-direction: column;
        gap: 0.375rem;
      }

      .agents-help {
        margin: 0;
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
        line-height: 1.45;
      }

      .confirm-section {
        padding-top: 0.25rem;
      }

      .stepper {
        display: flex;
        flex-direction: column;
        gap: 0.625rem;
        list-style: none;
        margin: 0;
        padding: 0;
      }

      .step-row {
        display: flex;
        align-items: flex-start;
        gap: 0.625rem;
        font-size: 0.875rem;
        color: var(--scion-text-muted);
      }

      .step-row.step-done {
        color: var(--scion-text);
      }

      .step-row.step-active {
        color: var(--scion-text);
        font-weight: 600;
      }

      .step-row.step-error {
        color: var(--scion-danger-700);
        font-weight: 600;
      }

      .step-indicator {
        width: 1.25rem;
        height: 1.25rem;
        display: inline-flex;
        align-items: center;
        justify-content: center;
        flex-shrink: 0;
        margin-top: 0.05rem;
      }

      .step-row.step-done .step-indicator {
        color: var(--scion-success-600);
      }

      .step-row.step-error .step-indicator {
        color: var(--scion-danger-600);
      }

      .reincarnation-list {
        list-style: none;
        margin: 0.5rem 0 0;
        padding: 0;
        display: flex;
        flex-direction: column;
        gap: 0.375rem;
      }

      .reincarnation-row {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.5rem;
        padding: 0.375rem 0.625rem;
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius-sm);
        font-size: 0.8125rem;
      }

      .reincarnation-row a {
        color: var(--scion-primary-600);
        text-decoration: none;
        font-family: var(--scion-font-mono);
      }

      .reincarnation-row a:hover {
        text-decoration: underline;
      }

      .reincarnation-detail {
        color: var(--scion-text-secondary);
        font-size: 0.75rem;
        margin-top: 0.125rem;
      }

      .dialog-footer {
        display: flex;
        justify-content: flex-end;
        gap: 0.5rem;
      }
    `,
  ];

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.clearTimers();
    this.open = false;
  }

  /** Opens the dialog in the form view, resetting inputs and running preflight if ready. */
  show(existingMigration?: ProjectWorkspaceMigration | null): void {
    this.clearTimers();
    this.submitError = '';
    this.pollError = '';
    this.preflightError = '';
    this.preflightChecks = [];
    this.preflightRan = false;
    this.confirmed = false;
    this.submitting = false;
    this.retryingReincarnate = false;
    this.lastActiveStep = null;

    if (
      existingMigration &&
      (isWorkspaceMigrationActiveState(existingMigration.state) ||
        existingMigration.state === 'completed_with_warnings')
    ) {
      this.migration = existingMigration;
      this.recordActiveStep(existingMigration.state);
      this.view = 'progress';
      this.open = true;
      if (isWorkspaceMigrationActiveState(existingMigration.state)) {
        this.schedulePoll();
      }
      return;
    }

    this.migration = null;
    this.view = 'form';
    this.gitRemoteInput = this.project?.gitRemote ?? '';
    this.branchInput = this.project?.labels?.['scion.dev/default-branch'] ?? '';
    this.resolvedBranchHint = this.branchInput || DEFAULT_BRANCH;
    this.preserveAsInput = DEFAULT_PRESERVE_AS;
    this.showPreserveAsField = false;
    // Design §4 & §5: default to 'running' when any agent is running, else 'none'.
    this.reincarnateScope = this.runningAgentCount > 0 ? 'running' : 'none';
    this.open = true;

    if (this.effectiveRemote && !this.remoteValidationError) {
      void this.runDryRun();
    }
  }

  hide(): void {
    this.clearTimers();
    this.open = false;
  }

  private clearTimers(): void {
    this.dryRunSeq++;
    if (this.dryRunTimer !== null) {
      clearTimeout(this.dryRunTimer);
      this.dryRunTimer = null;
    }
    if (this.dryRunAbort) {
      this.dryRunAbort.abort();
      this.dryRunAbort = null;
    }
    this.pollSeq++;
    if (this.pollTimer !== null) {
      clearTimeout(this.pollTimer);
      this.pollTimer = null;
    }
    if (this.pollAbort) {
      this.pollAbort.abort();
      this.pollAbort = null;
    }
  }

  private get isReadOnlyRemote(): boolean {
    return Boolean(this.project?.gitRemote);
  }

  private get effectiveRemote(): string {
    return this.isReadOnlyRemote
      ? (this.project?.gitRemote ?? '')
      : trimRemote(this.gitRemoteInput);
  }

  private get remoteValidationError(): string | null {
    const raw = this.effectiveRemote;
    if (!raw) return null;
    if (this.isReadOnlyRemote) return null;
    const cleaned = stripQueryAndFragment(raw);
    if (!cleaned) return 'Git remote URL is invalid.';
    return validateGitRemote(cleaned);
  }

  private get preserveAsError(): string | null {
    if (!this.showPreserveAsField) return null;
    const val = this.preserveAsInput.trim();
    if (!val) return 'Directory name is required.';
    if (!isValidPreserveAsSlug(val)) {
      return 'Use lowercase letters, numbers, and internal hyphens (e.g. orig-workspace-2).';
    }
    return null;
  }

  private get hasBlockingCheck(): boolean {
    return this.preflightChecks.some((c) => c.status === 'block');
  }

  private get canSubmit(): boolean {
    if (this.submitting || this.preflightLoading) return false;
    if (!this.effectiveRemote || this.remoteValidationError) return false;
    if (this.preserveAsError) return false;
    if (!this.preflightRan || this.preflightError || this.hasBlockingCheck) return false;
    return this.confirmed;
  }

  private scheduleDryRun(): void {
    if (this.dryRunTimer !== null) {
      clearTimeout(this.dryRunTimer);
      this.dryRunTimer = null;
    }
    this.preflightRan = false;
    this.preflightError = '';

    if (!this.effectiveRemote || this.remoteValidationError || this.preserveAsError) {
      this.preflightChecks = [];
      return;
    }

    if (this.dryRunDebounceMs <= 0) {
      void this.runDryRun();
      return;
    }

    this.dryRunTimer = setTimeout(() => {
      this.dryRunTimer = null;
      void this.runDryRun();
    }, this.dryRunDebounceMs);
  }

  private buildRequestPayload() {
    const branch = this.branchInput.trim();
    const preserveAs = this.preserveAsInput.trim() || DEFAULT_PRESERVE_AS;
    return {
      targetMode: 'clone-per-agent' as const,
      gitRemote: this.effectiveRemote,
      ...(branch ? { defaultBranch: branch } : {}),
      preserveAs,
      reincarnate: this.reincarnateScope,
    };
  }

  private async runDryRun(): Promise<void> {
    if (!this.project) return;
    if (!this.effectiveRemote || this.remoteValidationError || this.preserveAsError) return;

    if (this.dryRunAbort) {
      this.dryRunAbort.abort();
    }
    const controller = new AbortController();
    this.dryRunAbort = controller;
    const seq = ++this.dryRunSeq;

    this.preflightLoading = true;
    this.preflightError = '';

    try {
      const result = await dryRunWorkspaceMigration(
        this.project.id,
        this.buildRequestPayload(),
        controller.signal
      );
      if (seq !== this.dryRunSeq) return;
      this.preflightChecks = result.preflight;
      this.preflightRan = true;
      if (result.migration?.defaultBranch) {
        this.resolvedBranchHint = result.migration.defaultBranch;
      }
      // Design §3: on preserve_dir_conflict, reveal the rename field prefilled with orig-workspace-2
      // and re-run dryRun once so displayed checks match the prefilled directory name.
      const hasConflict = result.preflight.some(
        (c) => c.check === 'preserve_dir_conflict' && c.status === 'block'
      );
      if (hasConflict && !this.showPreserveAsField) {
        this.showPreserveAsField = true;
        if (this.preserveAsInput.trim() === DEFAULT_PRESERVE_AS) {
          this.preserveAsInput = `${DEFAULT_PRESERVE_AS}-2`;
          this.scheduleDryRun();
        }
      }
    } catch (err) {
      if (seq !== this.dryRunSeq) return;
      if (err instanceof DOMException && err.name === 'AbortError') return;
      this.preflightError = err instanceof Error ? err.message : 'Preflight check failed';
      this.preflightRan = false;
    } finally {
      if (seq === this.dryRunSeq) {
        this.preflightLoading = false;
      }
    }
  }

  private async handleSubmit(): Promise<void> {
    if (!this.project || !this.canSubmit) return;
    this.submitting = true;
    this.submitError = '';

    try {
      const res = await startWorkspaceMigration(this.project.id, this.buildRequestPayload());
      this.view = 'progress';
      this.handleMigrationStateTransition(res.migration, true);
    } catch (err) {
      if (err instanceof WorkspaceMigrationBlockedError) {
        this.preflightChecks = err.preflight;
        this.preflightRan = true;
        this.submitError = err.message;
      } else {
        this.submitError = err instanceof Error ? err.message : 'Failed to start migration';
      }
    } finally {
      this.submitting = false;
    }
  }

  private recordActiveStep(state: string): void {
    const activeMap: Record<string, StepDef['id']> = {
      claimed: 'checking',
      moving: 'moving',
      committing: 'committing',
      reincarnating: 'reincarnating',
    };
    const step = activeMap[state];
    if (step) {
      this.lastActiveStep = step;
    }
  }

  private inferFailedStep(mig: ProjectWorkspaceMigration): StepDef['id'] {
    const stepMap: Record<string, StepDef['id']> = {
      claimed: 'checking',
      moving: 'moving',
      committing: 'committing',
      reincarnating: 'reincarnating',
    };
    if (mig.step && stepMap[mig.step]) {
      return stepMap[mig.step];
    }
    const code = mig.errorCode ?? '';
    if (code.startsWith('move_') || code === 'rollback_failed' || code.startsWith('resume_')) {
      return 'moving';
    }
    if (code.startsWith('commit_')) {
      return 'committing';
    }
    if (code.startsWith('reincarnation_') || code.startsWith('reincarnate_')) {
      return 'reincarnating';
    }
    return this.lastActiveStep ?? 'checking';
  }

  private handleMigrationStateTransition(mig: ProjectWorkspaceMigration, forceEmit = false): void {
    const prevState = this.migration?.state;
    this.migration = mig;
    this.pollError = '';
    this.recordActiveStep(mig.state);

    if (isWorkspaceMigrationActiveState(mig.state)) {
      if (forceEmit || mig.state !== prevState) {
        this.dispatchEvent(
          new CustomEvent(WORKSPACE_MIGRATION_UPDATED_EVENT, {
            detail: { migration: mig },
            bubbles: true,
            composed: true,
          })
        );
      }
      this.schedulePoll();
      return;
    }

    if (this.pollTimer !== null) {
      clearTimeout(this.pollTimer);
      this.pollTimer = null;
    }

    if (mig.state === 'completed') {
      const preserveName = mig.preserveAs || DEFAULT_PRESERVE_AS;
      const skipped = (mig.reincarnations ?? []).filter((r) => r.outcome === 'skipped');
      this.dispatchEvent(
        new CustomEvent(WORKSPACE_MIGRATION_COMPLETED_EVENT, {
          detail: { migration: mig },
          bubbles: true,
          composed: true,
        })
      );
      if (skipped.length > 0) {
        showToast(
          `Project migrated to clone per agent (${skipped.length} agent${skipped.length === 1 ? '' : 's'} skipped).`,
          'warning'
        );
        return;
      }
      showToast(
        `Project migrated to clone per agent. Previous workspace preserved as ${preserveName}.`,
        'success'
      );
      this.open = false;
      return;
    }

    if (mig.state === 'completed_with_warnings' || mig.state === 'needs_attention') {
      this.dispatchEvent(
        new CustomEvent(WORKSPACE_MIGRATION_UPDATED_EVENT, {
          detail: { migration: mig },
          bubbles: true,
          composed: true,
        })
      );
    }
  }

  private schedulePoll(): void {
    if (!this.isConnected || !this.open) return;
    if (this.pollTimer !== null) {
      clearTimeout(this.pollTimer);
    }
    this.pollTimer = setTimeout(() => {
      this.pollTimer = null;
      void this.pollLatest();
    }, this.pollIntervalMs);
  }

  private async pollLatest(): Promise<void> {
    if (!this.project || !this.isConnected || !this.open) return;
    if (this.pollAbort) {
      this.pollAbort.abort();
    }
    const controller = new AbortController();
    this.pollAbort = controller;
    const seq = ++this.pollSeq;

    try {
      const latest = await getLatestWorkspaceMigration(this.project.id, controller.signal);
      if (!this.isConnected || !this.open || seq !== this.pollSeq) return;
      if (!latest) {
        this.pollError = 'Migration record is no longer available.';
        return;
      }
      this.handleMigrationStateTransition(latest);
    } catch (err) {
      if (!this.isConnected || !this.open || seq !== this.pollSeq) return;
      if (err instanceof DOMException && err.name === 'AbortError') return;
      this.pollError = err instanceof Error ? err.message : 'Failed to refresh migration status';
      this.schedulePoll();
    } finally {
      if (this.pollAbort === controller) {
        this.pollAbort = null;
      }
    }
  }

  private async handleRetryReincarnate(): Promise<void> {
    if (!this.project || !this.migration || this.retryingReincarnate) return;
    this.retryingReincarnate = true;
    this.pollError = '';
    const scope = this.migration.reincarnateScope === 'all' ? 'all' : 'running';
    try {
      const updated = await reincarnateWorkspaceMigration(
        this.project.id,
        this.migration.id,
        scope
      );
      this.handleMigrationStateTransition(updated);
    } catch (err) {
      this.pollError = err instanceof Error ? err.message : 'Failed to retry reincarnation';
    } finally {
      this.retryingReincarnate = false;
    }
  }

  private handleRequestClose(e: CustomEvent): void {
    if (e.target !== e.currentTarget) return;
    if (this.submitting) {
      e.preventDefault();
      return;
    }
    this.hide();
  }

  private handleHide(e: Event): void {
    if (e.target !== e.currentTarget) return;
    this.clearTimers();
    this.open = false;
  }

  private renderCheckFix(check: WorkspaceMigrationPreflightCheck): TemplateResult | typeof nothing {
    if (!this.project || check.status === 'ok') return nothing;
    const { fixKind } = presentPreflightCheck(check.check, check.status);
    if (!fixKind) return nothing;
    const pid = encodeURIComponent(this.project.id);

    if (fixKind === 'credentials') {
      return html`
        <div class="check-fix-links">
          <a href="/projects/${pid}/integrations/github">GitHub App</a>
          <a href="/projects/${pid}/integrations/scm">Git SSH key</a>
          <a href="/projects/${pid}/settings?tab=secrets">Project secrets</a>
        </div>
      `;
    }

    if (fixKind === 'rename') {
      return html`
        <div class="check-fix-links">
          <sl-button
            size="small"
            variant="default"
            @click=${() => {
              this.showPreserveAsField = true;
              if (this.preserveAsInput.trim() === DEFAULT_PRESERVE_AS) {
                this.preserveAsInput = `${DEFAULT_PRESERVE_AS}-2`;
              }
              this.scheduleDryRun();
            }}
          >
            Use another directory name
          </sl-button>
        </div>
      `;
    }

    if (fixKind === 'retry') {
      return html`
        <div class="check-fix-links">
          <sl-button
            size="small"
            variant="default"
            ?disabled=${this.preflightLoading}
            @click=${() => void this.runDryRun()}
          >
            Retry in a moment
          </sl-button>
        </div>
      `;
    }

    return nothing;
  }

  private renderCheckItem(check: WorkspaceMigrationPreflightCheck): TemplateResult {
    const info = presentPreflightCheck(check.check, check.status);
    const iconName =
      check.status === 'block'
        ? 'x-circle-fill'
        : check.status === 'warn'
          ? 'exclamation-triangle'
          : 'check-circle-fill';

    return html`
      <li
        class="check-item status-${check.status}"
        data-check-code=${check.check}
        data-check-status=${check.status}
      >
        <sl-icon class="check-icon" name=${iconName}></sl-icon>
        <div class="check-content">
          <span class="check-title">${info.title}</span>
          ${check.detail ? html`<span class="check-detail">${check.detail}</span>` : nothing}
          ${check.agents && check.agents.length > 0
            ? html`<span class="check-agents">Agents: ${check.agents.join(', ')}</span>`
            : nothing}
          ${this.renderCheckFix(check)}
        </div>
      </li>
    `;
  }

  private renderPreflightResults(): TemplateResult {
    const blocks = this.preflightChecks.filter((c) => c.status === 'block');
    const warns = this.preflightChecks.filter((c) => c.status === 'warn');
    const oks = this.preflightChecks.filter((c) => c.status === 'ok');
    const actionable = [...blocks, ...warns];

    return html`
      ${actionable.length > 0
        ? html`
            <ul class="checks-list" data-actionable-checks>
              ${actionable.map((check) => this.renderCheckItem(check))}
            </ul>
          `
        : nothing}
      ${oks.length > 0
        ? html`
            <sl-details
              class="passed-checks-disclosure"
              summary="${oks.length} check${oks.length === 1 ? '' : 's'} passed"
              data-passed-checks-disclosure
            >
              <ul class="checks-list" data-passed-checks-list>
                ${oks.map((check) => this.renderCheckItem(check))}
              </ul>
            </sl-details>
          `
        : nothing}
    `;
  }

  private renderFormView(): TemplateResult {
    const remoteDisplay = this.effectiveRemote
      ? displayGitRemote(this.effectiveRemote) || this.effectiveRemote
      : 'your Git repository';
    const preserveName = this.preserveAsInput.trim() || DEFAULT_PRESERVE_AS;
    const remoteErr = this.remoteValidationError;
    const preserveErr = this.preserveAsError;

    return html`
      <div class="dialog-body">
        <p class="intro-text" data-migration-intro>
          New agents will each clone <strong>${remoteDisplay}</strong> instead of sharing one
          workspace. Your current workspace is kept, unchanged, as the shared directory
          <strong>${preserveName}</strong> (<code>/scion-volumes/${preserveName}</code>). Running
          agents keep working there until they restart; every agent gets a fresh clone the next time
          it starts.
        </p>

        <div class="form-grid">
          ${this.isReadOnlyRemote
            ? html`
                <div class="readonly-remote" data-readonly-remote>
                  <span class="readonly-label">Git remote</span>
                  <div class="readonly-value">${this.project?.gitRemote}</div>
                </div>
              `
            : html`
                <div>
                  <sl-input
                    label="Git remote URL"
                    placeholder="https://github.com/org/repo"
                    .value=${this.gitRemoteInput}
                    data-remote-input
                    @sl-input=${(e: Event) => {
                      this.gitRemoteInput = (e.target as HTMLInputElement).value;
                      this.submitError = '';
                      this.scheduleDryRun();
                    }}
                  ></sl-input>
                  ${remoteErr
                    ? html`<p class="field-error" data-remote-error>${remoteErr}</p>`
                    : nothing}
                </div>
              `}

          <sl-input
            label="Default branch (optional)"
            placeholder=${this.resolvedBranchHint}
            .value=${this.branchInput}
            data-branch-input
            @sl-input=${(e: Event) => {
              this.branchInput = (e.target as HTMLInputElement).value;
              this.submitError = '';
              this.scheduleDryRun();
            }}
          ></sl-input>

          ${this.showPreserveAsField
            ? html`
                <div>
                  <sl-input
                    label="Preserve workspace as"
                    help-text="Shared directory name under /scion-volumes/"
                    .value=${this.preserveAsInput}
                    data-preserve-as-input
                    @sl-input=${(e: Event) => {
                      this.preserveAsInput = (e.target as HTMLInputElement).value;
                      this.submitError = '';
                      this.scheduleDryRun();
                    }}
                  ></sl-input>
                  ${preserveErr
                    ? html`<p class="field-error" data-preserve-as-error>${preserveErr}</p>`
                    : nothing}
                </div>
              `
            : nothing}
        </div>

        <div class="checks-section" data-preflight-section aria-live="polite">
          <div class="checks-header">
            <h3 class="section-title">Preflight checks</h3>
            ${this.effectiveRemote && !remoteErr
              ? html`
                  <sl-button
                    size="small"
                    variant="text"
                    ?disabled=${this.preflightLoading}
                    @click=${() => void this.runDryRun()}
                  >
                    <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                    Re-check
                  </sl-button>
                `
              : nothing}
          </div>

          ${this.preflightLoading
            ? html`
                <div class="checks-loading">
                  <sl-spinner></sl-spinner>
                  <span>Running preflight checks…</span>
                </div>
              `
            : this.preflightError
              ? html`
                  <sl-alert variant="danger" open>
                    <sl-icon slot="icon" name="x-circle-fill"></sl-icon>
                    ${this.preflightError}
                  </sl-alert>
                `
              : this.preflightChecks.length > 0
                ? this.renderPreflightResults()
                : this.preflightRan
                  ? html`
                      <div class="check-item status-ok">
                        <sl-icon class="check-icon" name="check-circle-fill"></sl-icon>
                        <div class="check-content">
                          <span class="check-title">All preflight checks passed</span>
                        </div>
                      </div>
                    `
                  : html`
                      <div class="checks-loading">
                        <sl-icon name="info-circle"></sl-icon>
                        <span>Enter a valid Git remote URL to run preflight checks.</span>
                      </div>
                    `}
        </div>

        <div class="agents-section">
          <sl-radio-group
            label="After migrating, reincarnate:"
            .value=${this.reincarnateScope}
            data-reincarnate-group
            @sl-change=${(e: Event) => {
              this.reincarnateScope = (e.target as HTMLInputElement)
                .value as WorkspaceMigrationReincarnateScope;
            }}
          >
            <sl-radio value="running">
              ${this.runningAgentCount} running agent${this.runningAgentCount === 1 ? '' : 's'}
            </sl-radio>
            <sl-radio value="all">
              All ${this.totalAgentCount} agent${this.totalAgentCount === 1 ? '' : 's'}
            </sl-radio>
            <sl-radio value="none">None — agents switch when they next restart</sl-radio>
          </sl-radio-group>
          <p class="agents-help">
            Reincarnating stops the agent and starts a new generation with the same name, history,
            and a handoff note pointing at <code>/scion-volumes/${preserveName}</code>.
          </p>
        </div>

        <div class="confirm-section">
          <sl-checkbox
            ?checked=${this.confirmed}
            data-confirm-checkbox
            @sl-change=${(e: Event) => {
              this.confirmed = (e.target as HTMLInputElement).checked;
            }}
          >
            I understand agents will no longer share a workspace
          </sl-checkbox>
        </div>

        ${this.submitError
          ? html`
              <sl-alert variant="danger" open>
                <sl-icon slot="icon" name="x-circle-fill"></sl-icon>
                ${this.submitError}
              </sl-alert>
            `
          : nothing}
      </div>
    `;
  }

  private getStepperSteps(mig: ProjectWorkspaceMigration): StepDef[] {
    const includeReincarnate =
      (mig.reincarnateScope && mig.reincarnateScope !== 'none') ||
      (mig.reincarnations && mig.reincarnations.length > 0) ||
      mig.state === 'reincarnating';

    const steps: StepDef[] = [
      { id: 'checking', label: 'Checking project and agents' },
      { id: 'moving', label: `Moving workspace to ${mig.preserveAs || DEFAULT_PRESERVE_AS}` },
      { id: 'committing', label: 'Updating project configuration' },
    ];
    if (includeReincarnate) {
      const total = mig.reincarnations?.length ?? 0;
      const done = mig.reincarnations?.filter((r) => r.outcome !== 'pending').length ?? 0;
      const suffix = total > 0 ? ` (${done}/${total})` : '';
      steps.push({ id: 'reincarnating', label: `Reincarnating agents${suffix}` });
    }
    steps.push({ id: 'done', label: 'Done' });
    return steps;
  }

  private stepStatus(
    stepId: StepDef['id'],
    mig: ProjectWorkspaceMigration
  ): 'done' | 'active' | 'pending' | 'error' {
    const order: StepDef['id'][] = ['checking', 'moving', 'committing', 'reincarnating', 'done'];
    const stateToStep: Record<string, StepDef['id']> = {
      claimed: 'checking',
      moving: 'moving',
      committing: 'committing',
      reincarnating: 'reincarnating',
      completed: 'done',
      completed_with_warnings: 'done',
    };

    if (mig.state === 'completed' || mig.state === 'completed_with_warnings') {
      return 'done';
    }

    if (mig.state === 'failed' || mig.state === 'needs_attention' || mig.state === 'rolling_back') {
      const failStep = this.inferFailedStep(mig);
      const failIdx = order.indexOf(failStep);
      const curIdx = order.indexOf(stepId);
      if (curIdx < failIdx) return 'done';
      if (curIdx === failIdx) return 'error';
      return 'pending';
    }

    const currentStep = stateToStep[mig.state] ?? 'checking';
    const currentIdx = order.indexOf(currentStep);
    const curIdx = order.indexOf(stepId);
    if (curIdx < currentIdx) return 'done';
    if (curIdx === currentIdx) return 'active';
    return 'pending';
  }

  private renderReincarnationRows(items: WorkspaceMigrationReincarnation[]): TemplateResult {
    return html`
      <ul class="reincarnation-list" data-reincarnation-list>
        ${items.map((item) => {
          const variant =
            item.outcome === 'completed'
              ? 'success'
              : item.outcome === 'failed'
                ? 'danger'
                : item.outcome === 'skipped'
                  ? 'warning'
                  : 'neutral';
          return html`
            <li class="reincarnation-row">
              <div>
                <a href="/agents/${encodeURIComponent(item.agentId)}">${item.agentId}</a>
                ${item.detail
                  ? html`<div class="reincarnation-detail">${item.detail}</div>`
                  : nothing}
              </div>
              <sl-badge variant=${variant}>${item.outcome}</sl-badge>
            </li>
          `;
        })}
      </ul>
    `;
  }

  private renderProgressView(): TemplateResult {
    const mig = this.migration;
    if (!mig) return html``;

    const steps = this.getStepperSteps(mig);
    const reincarnations = mig.reincarnations ?? [];
    const failedOrSkipped = reincarnations.filter(
      (r) => r.outcome === 'failed' || r.outcome === 'skipped'
    );
    const skippedOnly = reincarnations.filter((r) => r.outcome === 'skipped');

    return html`
      <div
        class="dialog-body"
        data-migration-progress
        data-migration-state=${mig.state}
        aria-live="polite"
      >
        <ol class="stepper">
          ${steps.map((step) => {
            const status = this.stepStatus(step.id, mig);
            return html`
              <li class="step-row step-${status}" data-step=${step.id} data-step-status=${status}>
                <span class="step-indicator">
                  ${status === 'done'
                    ? html`<sl-icon name="check-circle-fill"></sl-icon>`
                    : status === 'active'
                      ? html`<sl-spinner></sl-spinner>`
                      : status === 'error'
                        ? html`<sl-icon name="x-circle-fill"></sl-icon>`
                        : html`<sl-icon name="circle"></sl-icon>`}
                </span>
                <div>
                  <span>${step.label}</span>
                  ${step.id === 'reincarnating' &&
                  mig.state === 'reincarnating' &&
                  reincarnations.length > 0
                    ? this.renderReincarnationRows(reincarnations)
                    : nothing}
                </div>
              </li>
            `;
          })}
        </ol>

        ${mig.state === 'rolling_back'
          ? html`
              <sl-alert variant="warning" open>
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                Migration encountered an error and is rolling back to the original workspace…
              </sl-alert>
            `
          : nothing}
        ${mig.state === 'completed' && skippedOnly.length > 0
          ? html`
              <sl-alert variant="warning" open data-completed-with-skipped>
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                <strong>Project migrated to clone per agent.</strong>
                ${skippedOnly.length} agent${skippedOnly.length === 1 ? ' was' : 's were'} skipped
                during reincarnation (they will switch on next restart).
              </sl-alert>
              ${this.renderReincarnationRows(skippedOnly)}
            `
          : nothing}
        ${mig.state === 'completed_with_warnings'
          ? html`
              <sl-alert variant="warning" open data-completed-with-warnings>
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                <strong>Project migrated with warnings.</strong>
                <div>
                  ${mig.errorCode
                    ? describeWorkspaceMigrationError(mig.errorCode)
                    : 'The project is now on clone-per-agent, but some agents could not be reincarnated.'}
                </div>
                ${mig.errorDetail ? html`<div>${mig.errorDetail}</div>` : nothing}
              </sl-alert>
              ${failedOrSkipped.length > 0
                ? this.renderReincarnationRows(failedOrSkipped)
                : nothing}
            `
          : nothing}
        ${mig.state === 'failed'
          ? html`
              <sl-alert variant="danger" open data-migration-failed>
                <sl-icon slot="icon" name="x-circle-fill"></sl-icon>
                <strong>${describeWorkspaceMigrationError(mig.errorCode)}</strong>
                ${mig.errorDetail ? html`<div>${mig.errorDetail}</div>` : nothing}
                <div>Nothing was changed.</div>
              </sl-alert>
            `
          : nothing}
        ${mig.state === 'needs_attention'
          ? html`
              <sl-alert variant="danger" open data-migration-needs-attention>
                <sl-icon slot="icon" name="x-circle-fill"></sl-icon>
                <strong>Administrator intervention required.</strong>
                <div>${describeWorkspaceMigrationError(mig.errorCode)}</div>
                ${mig.errorDetail ? html`<div>${mig.errorDetail}</div>` : nothing}
              </sl-alert>
            `
          : nothing}
        ${this.pollError
          ? html`
              <sl-alert variant="warning" open>
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${this.pollError}
              </sl-alert>
            `
          : nothing}
      </div>
    `;
  }

  private renderFooter(): TemplateResult {
    if (this.view === 'form') {
      return html`
        <div slot="footer" class="dialog-footer">
          <sl-button variant="default" ?disabled=${this.submitting} @click=${() => this.hide()}>
            Cancel
          </sl-button>
          <sl-button
            variant="primary"
            ?loading=${this.submitting}
            ?disabled=${!this.canSubmit}
            data-migrate-submit
            @click=${() => void this.handleSubmit()}
          >
            <sl-icon slot="prefix" name="git"></sl-icon>
            Migrate
          </sl-button>
        </div>
      `;
    }

    const state = this.migration?.state;
    return html`
      <div slot="footer" class="dialog-footer">
        ${state === 'completed_with_warnings'
          ? html`
              <sl-button
                variant="primary"
                ?loading=${this.retryingReincarnate}
                ?disabled=${this.retryingReincarnate}
                data-retry-reincarnate
                @click=${() => void this.handleRetryReincarnate()}
              >
                Retry
              </sl-button>
            `
          : nothing}
        ${state === 'failed'
          ? html`
              <sl-button
                variant="default"
                @click=${() => {
                  this.view = 'form';
                  this.confirmed = false;
                  void this.runDryRun();
                }}
              >
                Back
              </sl-button>
            `
          : nothing}
        <sl-button variant="default" @click=${() => this.hide()}>Close</sl-button>
      </div>
    `;
  }

  override render() {
    return html`
      <sl-dialog
        label="Migrate to Git (clone per agent)"
        ?open=${this.open}
        @sl-request-close=${this.handleRequestClose}
        @sl-hide=${this.handleHide}
      >
        ${this.view === 'form' ? this.renderFormView() : this.renderProgressView()}
        ${this.renderFooter()}
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-workspace-migration-dialog': ScionWorkspaceMigrationDialog;
  }
}
