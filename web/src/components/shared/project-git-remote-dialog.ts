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
 * Guided 2-step dialog for updating a git-backed project's remote URL
 * (`PUT /api/v1/projects/{id}/git-remote`, ptone/scion#469).
 *
 * - Step 1: Edit Git Remote URL & optional Default Branch with live client-side
 *   credential refusal, SCM provider badge, SSH transport hint, and debounced
 *   duplicate-remote advisory.
 * - Step 2: Review Hub `dryRun: true` impact report (GitHub App unbind/rebind,
 *   HTTPS provider secrets, SSH deploy key & host pin, agent reconciliation,
 *   and workspace / local-checkout guidance) and confirm.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import type { Project } from '../../shared/types.js';
import { detectScmProvider, scmProviderIcon } from '../../shared/scm.js';
import { apiFetch } from '../../client/api.js';
import {
  LABEL_DEFAULT_BRANCH,
  PROJECT_REMOTE_UPDATED_EVENT,
  cloneUrlCredentialHint,
  formatChangeKindLabel,
  isSSHGitRemote,
  normalizeGitRemote,
  resolveProjectCloneUrl,
  trimRemote,
  updateProjectGitRemote,
  type ProjectRemoteUpdatedDetail,
  type UpdateProjectGitRemoteRequest,
  type UpdateProjectGitRemoteResponse,
} from '../../client/git-remote.js';
import { copyToClipboard, showCopyFailedToast } from '../../utils/clipboard.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  projectSshKeyEnabled,
  scmMultiProviderEnabled,
} from '../../utils/feature-flags.js';
import { showToast } from '../../utils/toast.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from './dialog-keyboard.js';

export { PROJECT_REMOTE_UPDATED_EVENT, type ProjectRemoteUpdatedDetail };

type DialogStep = 'edit' | 'review';

interface DuplicateProjectSummary {
  id: string;
  name: string;
}

@customElement('scion-project-git-remote-dialog')
export class ScionProjectGitRemoteDialog extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);

  @property({ attribute: false })
  project: Project | null = null;

  /** Debounce delay (ms) for duplicate-remote lookup. Exposed for tests. */
  @property({ type: Number })
  duplicateDebounceMs = 350;

  @state() private open = false;
  @state() private step: DialogStep = 'edit';
  @state() private gitRemoteInput = '';
  @state() private defaultBranchInput = '';
  @state() private initialDefaultBranch = '';

  @state() private duplicateProjects: DuplicateProjectSummary[] = [];

  @state() private previewLoading = false;
  @state() private previewError: string | null = null;
  @state() private preview: UpdateProjectGitRemoteResponse | null = null;

  @state() private reconcileAgents = true;
  @state() private bindGitHubOnSave = false;
  @state() private selectedInstallationId = '';

  @state() private saving = false;
  @state() private saveError: string | null = null;
  @state() private copiedCmd = false;

  private duplicateTimer: ReturnType<typeof setTimeout> | null = null;
  private duplicateAbort: AbortController | null = null;
  private duplicateSeq = 0;
  private copiedTimer: ReturnType<typeof setTimeout> | null = null;

  private boundOnFeatureFlagsChanged = (): void => {
    this.requestUpdate();
  };

  static override styles = [
    keyboardSafeDialogStyles,
    css`
      :host {
        display: block;
      }

      sl-dialog::part(panel) {
        max-width: 40rem;
        width: 100%;
      }

      .dialog-body {
        display: flex;
        flex-direction: column;
        gap: 1rem;
      }

      .step-indicator {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
      }

      .step-pill {
        display: inline-flex;
        align-items: center;
        gap: 0.35rem;
        padding: 0.2rem 0.55rem;
        border-radius: var(--scion-radius-full);
        background: var(--scion-bg-subtle);
        color: var(--scion-text-muted);
        font-weight: 500;
      }

      .step-pill.active {
        background: var(--scion-primary-50);
        color: var(--scion-primary-700);
      }

      .field-group {
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
      }

      .hint-row {
        display: flex;
        align-items: center;
        flex-wrap: wrap;
        gap: 0.5rem;
        font-size: 0.8125rem;
      }

      .provider-badge {
        display: inline-flex;
        align-items: center;
        gap: 0.35rem;
        padding: 0.15rem 0.5rem;
        border-radius: var(--scion-radius-full);
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        color: var(--scion-text);
        font-size: 0.75rem;
        font-weight: 500;
      }

      .inline-hint {
        display: flex;
        align-items: flex-start;
        gap: 0.5rem;
        padding: 0.6rem 0.75rem;
        border-radius: var(--scion-radius);
        font-size: 0.8125rem;
        line-height: 1.45;
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        color: var(--scion-text-secondary);
      }

      .inline-hint sl-icon {
        flex-shrink: 0;
        margin-top: 0.125rem;
      }

      .inline-hint.error {
        background: var(--scion-error-bg);
        border-color: var(--scion-error-border);
        color: var(--scion-error-text);
      }

      .inline-hint.warning {
        background: var(--scion-warning-50);
        border-color: var(--scion-warning-300);
        color: var(--scion-warning-800);
      }

      .inline-hint.success {
        background: var(--scion-success-50);
        border-color: var(--scion-success-300);
        color: var(--scion-success-800);
      }

      .diff-card {
        display: flex;
        flex-direction: column;
        gap: 0.625rem;
        padding: 0.875rem 1rem;
        border-radius: var(--scion-radius);
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
      }

      .diff-header {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.5rem;
        flex-wrap: wrap;
      }

      .diff-title {
        font-size: 0.8125rem;
        font-weight: 600;
        color: var(--scion-text);
      }

      .diff-endpoints {
        display: flex;
        flex-direction: column;
        gap: 0.375rem;
        font-family: var(--scion-font-mono);
        font-size: 0.8125rem;
      }

      .diff-line {
        display: flex;
        align-items: center;
        flex-wrap: wrap;
        gap: 0.5rem;
        word-break: break-all;
      }

      .diff-label {
        font-family: var(--scion-font-sans);
        font-size: 0.75rem;
        font-weight: 600;
        color: var(--scion-text-muted);
        min-width: 3rem;
      }

      .impact-card {
        display: flex;
        flex-direction: column;
        gap: 0.625rem;
        padding: 0.875rem 1rem;
        border-radius: var(--scion-radius);
        background: var(--scion-surface);
        border: 1px solid var(--scion-border);
      }

      .impact-card-title {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        font-size: 0.875rem;
        font-weight: 600;
        color: var(--scion-text);
        margin: 0;
      }

      .impact-card-title sl-icon {
        color: var(--scion-text-muted);
      }

      .impact-text {
        margin: 0;
        font-size: 0.8125rem;
        line-height: 1.5;
        color: var(--scion-text-secondary);
      }

      .impact-card code,
      .inline-hint code {
        font-family: var(--scion-font-mono);
        font-size: 0.78rem;
        background: var(--scion-bg-subtle);
        padding: 0.1rem 0.3rem;
        border-radius: var(--scion-radius-sm);
        color: var(--scion-text);
      }

      .copy-cmd-row {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.5rem;
        padding: 0.5rem 0.65rem;
        border-radius: var(--scion-radius-sm);
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
      }

      .copy-cmd-row code {
        background: transparent;
        padding: 0;
        word-break: break-all;
      }

      .impact-list {
        margin: 0;
        padding-left: 1.25rem;
        font-size: 0.8125rem;
        line-height: 1.5;
        color: var(--scion-text-secondary);
      }

      .bind-section {
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
        padding-top: 0.25rem;
      }

      .dialog-footer {
        display: flex;
        align-items: center;
        justify-content: flex-end;
        gap: 0.5rem;
        width: 100%;
      }

      .dialog-footer .spacer {
        flex: 1;
      }
    `,
  ];

  override connectedCallback(): void {
    super.connectedCallback();
    if (typeof window !== 'undefined') {
      window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    if (typeof window !== 'undefined') {
      window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
    }
    this.clearTimers();
  }

  private clearTimers(): void {
    if (this.duplicateTimer !== null) {
      clearTimeout(this.duplicateTimer);
      this.duplicateTimer = null;
    }
    if (this.duplicateAbort) {
      this.duplicateAbort.abort();
      this.duplicateAbort = null;
    }
    if (this.copiedTimer !== null) {
      clearTimeout(this.copiedTimer);
      this.copiedTimer = null;
    }
  }

  /** Open the dialog pre-filled with the current project's clone URL and default branch. */
  public show(project?: Project | null): void {
    if (project !== undefined) {
      this.project = project;
    }
    this.clearTimers();
    const target = this.project;
    this.step = 'edit';
    this.gitRemoteInput = resolveProjectCloneUrl(target);
    this.initialDefaultBranch = (target?.labels?.[LABEL_DEFAULT_BRANCH] ?? '').trim();
    this.defaultBranchInput = this.initialDefaultBranch;
    this.duplicateProjects = [];
    this.previewLoading = false;
    this.previewError = null;
    this.preview = null;
    this.reconcileAgents = true;
    this.bindGitHubOnSave = false;
    this.selectedInstallationId = '';
    this.saving = false;
    this.saveError = null;
    this.copiedCmd = false;
    this.open = true;
  }

  /** Close and reset transient state. */
  public hide(): void {
    this.open = false;
    this.clearTimers();
  }

  private handleDialogAfterHide(e: Event): void {
    if (e.target !== e.currentTarget) return;
    this.hide();
  }

  private handleRemoteInput(value: string): void {
    this.gitRemoteInput = value;
    this.previewError = null;
    this.scheduleDuplicateLookup(value);
  }

  private scheduleDuplicateLookup(rawValue: string): void {
    if (this.duplicateTimer !== null) {
      clearTimeout(this.duplicateTimer);
      this.duplicateTimer = null;
    }
    if (this.duplicateAbort) {
      this.duplicateAbort.abort();
      this.duplicateAbort = null;
    }

    const trimmed = trimRemote(rawValue);
    if (!trimmed || cloneUrlCredentialHint(trimmed)) {
      this.duplicateProjects = [];
      return;
    }
    const normalized = normalizeGitRemote(trimmed);
    if (!normalized || !normalized.includes('/')) {
      this.duplicateProjects = [];
      return;
    }

    const seq = ++this.duplicateSeq;
    const run = async (): Promise<void> => {
      const controller = new AbortController();
      this.duplicateAbort = controller;
      try {
        const res = await apiFetch(`/api/v1/projects?gitRemote=${encodeURIComponent(normalized)}`, {
          signal: controller.signal,
          suppressAccessDeniedToast: true,
        });
        if (!this.isConnected || seq !== this.duplicateSeq) return;
        if (!res.ok) {
          this.duplicateProjects = [];
          return;
        }
        const data = (await res.json()) as { projects?: Array<{ id: string; name?: string }> };
        const currentId = this.project?.id ?? '';
        const others = (data.projects ?? [])
          .filter((p) => p.id && p.id !== currentId)
          .map((p) => ({ id: p.id, name: p.name || p.id }));
        this.duplicateProjects = others;
      } catch {
        if (seq === this.duplicateSeq) {
          this.duplicateProjects = [];
        }
      }
    };

    if (this.duplicateDebounceMs <= 0) {
      void run();
    } else {
      this.duplicateTimer = setTimeout(() => {
        this.duplicateTimer = null;
        void run();
      }, this.duplicateDebounceMs);
    }
  }

  private buildRequest(dryRun: boolean): UpdateProjectGitRemoteRequest {
    const req: UpdateProjectGitRemoteRequest = {
      gitRemote: trimRemote(this.gitRemoteInput),
      dryRun,
    };
    const trimmedBranch = this.defaultBranchInput.trim();
    if (trimmedBranch !== this.initialDefaultBranch) {
      req.defaultBranch = trimmedBranch;
    }
    if (!dryRun) {
      req.reconcileAgents = this.reconcileAgents;
      if (this.bindGitHubOnSave && this.selectedInstallationId) {
        const parsedId = Number(this.selectedInstallationId);
        if (Number.isInteger(parsedId) && parsedId > 0) {
          req.githubInstallationId = parsedId;
        }
      }
    }
    return req;
  }

  private async handleReviewChanges(): Promise<void> {
    if (!this.project?.id) return;
    const trimmed = trimRemote(this.gitRemoteInput);
    if (!trimmed) {
      this.previewError = 'Git Remote URL is required.';
      return;
    }
    const credHint = cloneUrlCredentialHint(trimmed);
    if (credHint) {
      this.previewError = credHint;
      return;
    }

    this.previewLoading = true;
    this.previewError = null;
    this.saveError = null;

    try {
      const result = await updateProjectGitRemote(this.project.id, this.buildRequest(true));
      this.preview = result;
      this.reconcileAgents = true;

      const bindable = result.githubApp.bindableInstallations ?? [];
      if (bindable.length === 1 && !result.githubApp.autoAssociateCandidate) {
        this.bindGitHubOnSave = true;
        this.selectedInstallationId = String(bindable[0].installationId);
      } else if (bindable.length > 0) {
        this.bindGitHubOnSave = false;
        this.selectedInstallationId = String(bindable[0].installationId);
      } else {
        this.bindGitHubOnSave = false;
        this.selectedInstallationId = '';
      }

      this.step = 'review';
    } catch (err) {
      this.previewError = err instanceof Error ? err.message : 'Failed to preview changes';
    } finally {
      this.previewLoading = false;
    }
  }

  private async handleConfirmSave(): Promise<void> {
    if (!this.project?.id || !this.preview) return;
    this.saving = true;
    this.saveError = null;

    try {
      const response = await updateProjectGitRemote(this.project.id, this.buildRequest(false));
      showToast('Git remote updated', 'success');
      const detail: ProjectRemoteUpdatedDetail = response.project
        ? { response, project: response.project }
        : { response };
      this.dispatchEvent(
        new CustomEvent<ProjectRemoteUpdatedDetail>(PROJECT_REMOTE_UPDATED_EVENT, {
          detail,
          bubbles: true,
          composed: true,
        })
      );
      this.hide();
    } catch (err) {
      this.saveError = err instanceof Error ? err.message : 'Failed to update git remote';
    } finally {
      this.saving = false;
    }
  }

  private async handleCopyCommand(cmd: string): Promise<void> {
    const ok = await copyToClipboard(cmd);
    if (!ok) {
      showCopyFailedToast();
      return;
    }
    this.copiedCmd = true;
    if (this.copiedTimer !== null) {
      clearTimeout(this.copiedTimer);
    }
    this.copiedTimer = setTimeout(() => {
      this.copiedCmd = false;
      this.copiedTimer = null;
    }, 2000);
  }

  private renderStep1(): TemplateResult {
    const trimmed = trimRemote(this.gitRemoteInput);
    const credHint = trimmed ? cloneUrlCredentialHint(trimmed) : null;
    const multiProvider = scmMultiProviderEnabled();
    const detectedProvider = multiProvider && trimmed ? detectScmProvider(trimmed) : null;
    const isSSH = trimmed ? isSSHGitRemote(trimmed) : false;

    return html`
      <div class="dialog-body" data-testid="git-remote-step-edit">
        <div class="field-group">
          <sl-input
            label="Git Remote URL"
            placeholder="https://github.com/org/repo.git"
            .value=${this.gitRemoteInput}
            ?disabled=${this.previewLoading}
            data-testid="git-remote-url-input"
            @sl-input=${(e: Event) => this.handleRemoteInput((e.target as HTMLInputElement).value)}
            @keydown=${(e: KeyboardEvent) => {
              if (e.key === 'Enter' && !this.previewLoading && trimmed && !credHint) {
                e.preventDefault();
                void this.handleReviewChanges();
              }
            }}
          ></sl-input>

          ${detectedProvider || isSSH
            ? html`
                <div class="hint-row">
                  ${detectedProvider
                    ? html`
                        <span class="provider-badge" data-testid="detected-provider-badge">
                          <sl-icon name=${scmProviderIcon(detectedProvider.provider)}></sl-icon>
                          ${detectedProvider.displayName}
                        </span>
                      `
                    : nothing}
                  ${isSSH
                    ? html`
                        <span class="provider-badge" data-testid="detected-transport-badge">
                          <sl-icon name="key"></sl-icon>
                          SSH transport
                        </span>
                      `
                    : nothing}
                </div>
              `
            : nothing}
          ${credHint
            ? html`
                <div class="inline-hint error" role="alert" data-testid="credential-url-hint">
                  <sl-icon name="exclamation-triangle"></sl-icon>
                  <span>${credHint}</span>
                </div>
              `
            : nothing}
          ${isSSH && projectSshKeyEnabled()
            ? html`
                <div class="inline-hint" data-testid="ssh-transport-hint">
                  <sl-icon name="key"></sl-icon>
                  <span>
                    SSH remotes authenticate with this project's SSH deploy key and require the git
                    host to be pinned in <code>known_hosts</code>.
                  </span>
                </div>
              `
            : nothing}
          ${this.duplicateProjects.length > 0
            ? html`
                <div class="inline-hint" data-testid="duplicate-remote-advisory">
                  <sl-icon name="info-circle"></sl-icon>
                  <span>
                    Also used by ${this.duplicateProjects.map((p) => p.name).join(', ')}. Multiple
                    projects may share the same git remote.
                  </span>
                </div>
              `
            : nothing}
        </div>

        <div class="field-group">
          <sl-input
            label="Default Branch (optional)"
            placeholder="main"
            clearable
            .value=${this.defaultBranchInput}
            ?disabled=${this.previewLoading}
            data-testid="git-remote-branch-input"
            @sl-input=${(e: Event) => {
              this.defaultBranchInput = (e.target as HTMLInputElement).value;
              this.previewError = null;
            }}
            @sl-clear=${() => {
              this.defaultBranchInput = '';
              this.previewError = null;
            }}
          ></sl-input>
        </div>

        ${this.previewError
          ? html`
              <div class="inline-hint error" role="alert" data-testid="git-remote-preview-error">
                <sl-icon name="exclamation-triangle"></sl-icon>
                <span>${this.previewError}</span>
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private renderGitHubImpact(
    preview: UpdateProjectGitRemoteResponse
  ): TemplateResult | typeof nothing {
    const gh = preview.githubApp;
    const bindable = gh.bindableInstallations ?? [];
    const hasContent = gh.willUnbind || gh.autoAssociateCandidate !== null || bindable.length > 0;
    if (!hasContent) return nothing;

    const clearedRepos = gh.extraReposCleared ?? [];

    return html`
      <div class="impact-card" data-testid="impact-card-github">
        <h3 class="impact-card-title">
          <sl-icon name="github"></sl-icon>
          GitHub App
        </h3>

        ${gh.willUnbind
          ? html`
              <div class="inline-hint warning" data-testid="github-unbind-warning">
                <sl-icon name="exclamation-triangle"></sl-icon>
                <div>
                  <div>
                    Will unbind GitHub App installation
                    ${gh.previousInstallationId != null
                      ? html`<code>#${gh.previousInstallationId}</code>`
                      : nothing}.
                  </div>
                  ${clearedRepos.length > 0
                    ? html`
                        <div>
                          Extra repositories cleared:
                          ${clearedRepos.map((r) => html`<code>${r}</code> `)}
                        </div>
                      `
                    : nothing}
                  ${gh.activeTriggerCount > 0
                    ? html`
                        <div>
                          ${gh.activeTriggerCount} GitHub
                          ${gh.activeTriggerCount === 1 ? 'trigger' : 'triggers'} will pause until
                          re-associated.
                        </div>
                      `
                    : nothing}
                </div>
              </div>
            `
          : nothing}
        ${gh.autoAssociateCandidate
          ? html`
              <div class="inline-hint success" data-testid="github-auto-associate-note">
                <sl-icon name="check-circle"></sl-icon>
                <span>
                  Will automatically associate with installation
                  <code>#${gh.autoAssociateCandidate.installationId}</code>
                  (<code>${gh.autoAssociateCandidate.accountLogin}</code>).
                </span>
              </div>
            `
          : nothing}
        ${bindable.length > 0
          ? html`
              <div class="bind-section" data-testid="github-admin-bind-section">
                <sl-checkbox
                  ?checked=${this.bindGitHubOnSave}
                  data-testid="github-bind-checkbox"
                  @sl-change=${(e: Event) => {
                    this.bindGitHubOnSave = (e.target as HTMLInputElement).checked;
                  }}
                >
                  Bind to GitHub App installation on save
                </sl-checkbox>
                ${this.bindGitHubOnSave
                  ? html`
                      <sl-select
                        label="GitHub App Installation"
                        .value=${this.selectedInstallationId}
                        data-testid="github-bind-select"
                        @sl-change=${(e: Event) => {
                          this.selectedInstallationId = (e.target as HTMLSelectElement).value;
                        }}
                      >
                        ${bindable.map(
                          (inst) => html`
                            <sl-option value=${String(inst.installationId)}>
                              ${inst.accountLogin} (#${inst.installationId})
                            </sl-option>
                          `
                        )}
                      </sl-select>
                    `
                  : nothing}
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private renderHttpsCredentialsImpact(
    preview: UpdateProjectGitRemoteResponse
  ): TemplateResult | typeof nothing {
    if (!scmMultiProviderEnabled()) return nothing;
    if (preview.next.transport !== 'https') return nothing;

    const gh = preview.githubApp;
    const willKeepGitHubApp = gh.previouslyAssociated && !gh.willUnbind;
    const willHaveGitHubApp =
      willKeepGitHubApp ||
      gh.autoAssociateCandidate !== null ||
      (this.bindGitHubOnSave && Boolean(this.selectedInstallationId));
    if (willHaveGitHubApp) return nothing;

    const matching = preview.scm.matchingSecretKeys ?? [];
    const expected = preview.scm.expectedSecretKeys ?? [];
    if (matching.length === 0 && expected.length === 0) return nothing;

    return html`
      <div class="impact-card" data-testid="impact-card-https-creds">
        <h3 class="impact-card-title">
          <sl-icon name="shield-lock"></sl-icon>
          HTTPS Provider Credentials
        </h3>
        ${matching.length > 0
          ? html`
              <div class="inline-hint success" data-testid="https-matching-secrets">
                <sl-icon name="check-circle"></sl-icon>
                <span>
                  Will authenticate using existing project secret
                  ${matching.map((k, idx) => html`${idx > 0 ? ', ' : ''}<code>${k}</code>`)}.
                </span>
              </div>
            `
          : html`
              <div class="inline-hint" data-testid="https-expected-secrets">
                <sl-icon name="info-circle"></sl-icon>
                <span>
                  No matching project secret found. After saving, add
                  ${expected.map((k, idx) => html`${idx > 0 ? ' or ' : ''}<code>${k}</code>`)} in
                  Project Secrets.
                </span>
              </div>
            `}
      </div>
    `;
  }

  private renderSshImpact(
    preview: UpdateProjectGitRemoteResponse
  ): TemplateResult | typeof nothing {
    if (!projectSshKeyEnabled()) return nothing;
    if (preview.next.transport !== 'ssh') return nothing;

    const scm = preview.scm;
    const hostPort = scm.sshHost ? `${scm.sshHost}:${scm.sshPort || 22}` : 'the SSH host';

    return html`
      <div class="impact-card" data-testid="impact-card-ssh">
        <h3 class="impact-card-title">
          <sl-icon name="key"></sl-icon>
          SSH Deploy Key &amp; Host Pin
        </h3>
        <div
          class="inline-hint ${scm.sshKeyConfigured ? 'success' : 'warning'}"
          data-testid="ssh-key-status"
        >
          <sl-icon name=${scm.sshKeyConfigured ? 'check-circle' : 'exclamation-triangle'}></sl-icon>
          <span>
            ${scm.sshKeyConfigured
              ? html`Project SSH deploy key (<code>SCION_GIT_SSH_KEY</code>) is configured. Ensure
                its public key is authorized on the new repository.`
              : html`No project SSH deploy key is configured yet. Configure one in Integrations →
                Git &amp; SCM after saving.`}
          </span>
        </div>
        <div
          class="inline-hint ${scm.sshHostPinned ? 'success' : 'warning'}"
          data-testid="ssh-host-pin-status"
        >
          <sl-icon name=${scm.sshHostPinned ? 'check-circle' : 'exclamation-triangle'}></sl-icon>
          <span>
            ${scm.sshHostPinned
              ? html`Host <code>${hostPort}</code> is pinned in <code>known_hosts</code>.`
              : html`Host <code>${hostPort}</code> is not pinned. Scan and pin its host key in
                  Integrations → Git &amp; SCM after saving.`}
          </span>
        </div>
      </div>
    `;
  }

  private renderAgentsAndWorkspacesImpact(
    preview: UpdateProjectGitRemoteResponse
  ): TemplateResult | typeof nothing {
    const { agents, workspace, next } = preview;
    const isLinkedWorktree =
      workspace.projectType === 'linked' && workspace.sharingMode === 'worktree-per-agent';
    const showLocalCmd = isLinkedWorktree || Boolean(workspace.localCheckoutPath);
    const warnings = workspace.warnings ?? [];
    const hasContent =
      agents.matchingOldRemote > 0 || agents.running > 0 || showLocalCmd || warnings.length > 0;
    if (!hasContent) return nothing;

    const setUrlCmd = `git remote set-url origin ${next.cloneUrl}`;

    return html`
      <div class="impact-card" data-testid="impact-card-agents-workspaces">
        <h3 class="impact-card-title">
          <sl-icon name="cpu"></sl-icon>
          Agents &amp; Workspaces
        </h3>

        ${agents.matchingOldRemote > 0
          ? html`
              <sl-checkbox
                ?checked=${this.reconcileAgents}
                data-testid="reconcile-agents-checkbox"
                @sl-change=${(e: Event) => {
                  this.reconcileAgents = (e.target as HTMLInputElement).checked;
                }}
              >
                Update clone URL on ${agents.matchingOldRemote} existing
                ${agents.matchingOldRemote === 1 ? 'agent' : 'agents'} for future
                restarts/reincarnations
              </sl-checkbox>
            `
          : nothing}
        ${agents.running > 0
          ? html`
              <p class="impact-text" data-testid="running-agents-note">
                ${agents.running} running ${agents.running === 1 ? 'agent' : 'agents'} will keep
                their current in-container <code>origin</code> until updated inside the container or
                reincarnated.
              </p>
            `
          : nothing}
        ${showLocalCmd
          ? html`
              <div class="inline-hint warning" data-testid="linked-checkout-callout">
                <sl-icon name="diagram-3"></sl-icon>
                <div style="flex: 1; display: flex; flex-direction: column; gap: 0.4rem;">
                  <span>
                    Workstation-linked
                    checkout${workspace.localCheckoutPath
                      ? html` at <code>${workspace.localCheckoutPath}</code>`
                      : nothing}:
                    update your local <code>origin</code> before starting new agents:
                  </span>
                  <div class="copy-cmd-row">
                    <code>${setUrlCmd}</code>
                    <sl-button
                      size="small"
                      variant="default"
                      data-testid="copy-set-url-btn"
                      @click=${() => void this.handleCopyCommand(setUrlCmd)}
                    >
                      <sl-icon slot="prefix" name=${this.copiedCmd ? 'check' : 'copy'}></sl-icon>
                      ${this.copiedCmd ? 'Copied' : 'Copy'}
                    </sl-button>
                  </div>
                </div>
              </div>
            `
          : nothing}
        ${warnings.length > 0
          ? html`
              <div class="inline-hint warning" data-testid="workspace-warnings">
                <sl-icon name="exclamation-triangle"></sl-icon>
                <ul class="impact-list">
                  ${warnings.map((w) => html`<li>${w}</li>`)}
                </ul>
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private renderStep2(): TemplateResult {
    const preview = this.preview;
    if (!preview) return html``;

    const branchChanged = preview.previous.defaultBranch !== preview.next.defaultBranch;

    return html`
      <div class="dialog-body" data-testid="git-remote-step-review">
        <div class="diff-card" data-testid="git-remote-diff-summary">
          <div class="diff-header">
            <span class="diff-title">Remote Change Summary</span>
            <sl-badge variant="primary" pill data-testid="change-kind-badge">
              ${formatChangeKindLabel(preview.changeKind)}
            </sl-badge>
          </div>
          <div class="diff-endpoints">
            <div class="diff-line">
              <span class="diff-label">From</span>
              <span>${preview.previous.gitRemote}</span>
              <sl-badge variant="neutral"> ${preview.previous.transport.toUpperCase()} </sl-badge>
            </div>
            <div class="diff-line">
              <span class="diff-label">To</span>
              <span>${preview.next.gitRemote}</span>
              <sl-badge variant="neutral"> ${preview.next.transport.toUpperCase()} </sl-badge>
            </div>
            ${branchChanged
              ? html`
                  <div class="diff-line" data-testid="branch-diff-line">
                    <span class="diff-label">Branch</span>
                    <span> ${preview.previous.defaultBranch} → ${preview.next.defaultBranch} </span>
                  </div>
                `
              : nothing}
          </div>
        </div>

        ${this.renderGitHubImpact(preview)} ${this.renderHttpsCredentialsImpact(preview)}
        ${this.renderSshImpact(preview)} ${this.renderAgentsAndWorkspacesImpact(preview)}
        ${this.saveError
          ? html`
              <div class="inline-hint error" role="alert" data-testid="git-remote-save-error">
                <sl-icon name="exclamation-triangle"></sl-icon>
                <span>${this.saveError}</span>
              </div>
            `
          : nothing}
      </div>
    `;
  }

  override render(): TemplateResult {
    const trimmed = trimRemote(this.gitRemoteInput);
    const credHint = trimmed ? cloneUrlCredentialHint(trimmed) : null;
    const isDangerConfirm = Boolean(this.preview?.githubApp.willUnbind);

    return html`
      <sl-dialog
        label="Change Git Remote"
        ?open=${this.open}
        data-testid="project-git-remote-dialog"
        @sl-after-hide=${(e: Event) => this.handleDialogAfterHide(e)}
      >
        <div class="step-indicator" style="margin-bottom: 1rem;">
          <span class="step-pill ${this.step === 'edit' ? 'active' : ''}">1. Edit Remote</span>
          <sl-icon name="arrow-right"></sl-icon>
          <span class="step-pill ${this.step === 'review' ? 'active' : ''}">
            2. Review Impact
          </span>
        </div>

        ${this.step === 'edit' ? this.renderStep1() : this.renderStep2()}

        <div slot="footer" class="dialog-footer">
          ${this.step === 'review'
            ? html`
                <sl-button
                  variant="default"
                  data-testid="git-remote-back-btn"
                  ?disabled=${this.saving}
                  @click=${() => {
                    this.step = 'edit';
                    this.saveError = null;
                  }}
                >
                  <sl-icon slot="prefix" name="arrow-left"></sl-icon>
                  Back
                </sl-button>
                <span class="spacer"></span>
                <sl-button variant="default" ?disabled=${this.saving} @click=${() => this.hide()}>
                  Cancel
                </sl-button>
                <sl-button
                  variant=${isDangerConfirm ? 'danger' : 'primary'}
                  data-testid="git-remote-confirm-btn"
                  ?loading=${this.saving}
                  ?disabled=${this.saving}
                  @click=${() => void this.handleConfirmSave()}
                >
                  Update Git Remote
                </sl-button>
              `
            : html`
                <sl-button
                  variant="default"
                  ?disabled=${this.previewLoading}
                  @click=${() => this.hide()}
                >
                  Cancel
                </sl-button>
                <sl-button
                  variant="primary"
                  data-testid="git-remote-review-btn"
                  ?loading=${this.previewLoading}
                  ?disabled=${this.previewLoading || !trimmed || credHint !== null}
                  @click=${() => void this.handleReviewChanges()}
                >
                  Review Changes
                </sl-button>
              `}
        </div>
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-project-git-remote-dialog': ScionProjectGitRemoteDialog;
  }
}
