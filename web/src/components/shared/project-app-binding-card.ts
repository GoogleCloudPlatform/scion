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
 * Project Detail — Application Binding Card (<scion-project-app-binding-card>).
 *
 * Displays the bound Scion Application (name, version, commit SHA, source URL/ref,
 * read-only mount target, apply_state, Update-available badge when
 * latest.commit != commit), and human-only Upgrade / Rollback / Detach actions.
 */

import { LitElement, html, css, nothing, type PropertyValues } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import {
  detachProjectApp,
  fetchProjectApp,
  shortCommit,
  type AppLatestDrift,
  type AppSnapshot,
  type ProjectAppBinding,
} from '../../client/project-app.js';
import { shortDigest } from '../../client/project-bundle.js';
import { showToast } from '../../utils/toast.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from './dialog-keyboard.js';
import type { AppDiffMode } from './project-app-diff-dialog.js';

@customElement('scion-project-app-binding-card')
export class ScionProjectAppBindingCard extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);

  @property({ type: String }) projectId = '';
  @property({ type: Boolean }) canUpdate = false;

  @state() private binding: ProjectAppBinding | null = null;
  @state() private snapshot: AppSnapshot | null = null;
  @state() private latest: AppLatestDrift | null = null;
  @state() private loadError: string | null = null;

  @state() private diffDialogOpen = false;
  @state() private diffDialogMode: AppDiffMode = 'upgrade';
  @state() private diffDialogLoaded = false;

  @state() private detachDialogOpen = false;
  @state() private detaching = false;
  @state() private detachError: string | null = null;

  private loadGeneration = 0;

  static override styles = [
    keyboardSafeDialogStyles,
    css`
      :host {
        display: block;
      }

      .card {
        background: var(--scion-surface);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius-lg);
        box-shadow: var(--scion-shadow-sm);
        margin-bottom: 1.25rem;
        overflow: hidden;
      }

      .card.state-update {
        border-left: 4px solid var(--scion-status-warning);
      }

      .card.state-ok {
        border-left: 4px solid var(--scion-status-success);
      }

      .card.state-failed {
        border-left: 4px solid var(--scion-status-danger);
      }

      .card-top {
        padding: 1rem 1.25rem;
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 1rem;
        flex-wrap: wrap;
      }

      .card-identity {
        display: flex;
        align-items: center;
        gap: 0.75rem;
        min-width: 0;
        flex: 1 1 320px;
      }

      .app-icon {
        width: 2.25rem;
        height: 2.25rem;
        border-radius: var(--scion-radius);
        background: var(--scion-badge-primary-bg);
        color: var(--scion-badge-primary-text);
        display: inline-flex;
        align-items: center;
        justify-content: center;
        font-size: 1.125rem;
        flex-shrink: 0;
      }

      .card.state-failed .app-icon {
        background: var(--scion-badge-danger-bg);
        color: var(--scion-badge-danger-text);
      }

      .title-row {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        flex-wrap: wrap;
      }

      .app-name {
        font-size: var(--scion-font-size-base);
        font-weight: 700;
        color: var(--scion-text);
      }

      .subtitle {
        font-size: var(--scion-font-size-xs);
        color: var(--scion-text-muted);
        margin-top: 0.2rem;
      }

      .actions {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        flex-wrap: wrap;
        flex-shrink: 0;
      }

      .failed-banner {
        margin: 0 1.25rem 0.875rem;
        padding: 0.625rem 0.875rem;
        border-radius: var(--scion-radius);
        border: 1px solid var(--scion-error-border);
        background: var(--scion-error-bg);
        color: var(--scion-error-text);
        font-size: var(--scion-font-size-xs);
        display: flex;
        align-items: flex-start;
        gap: 0.5rem;
        line-height: 1.45;
      }

      .failed-banner sl-icon {
        font-size: 1rem;
        flex-shrink: 0;
        margin-top: 0.05rem;
      }

      .meta-grid {
        display: grid;
        grid-template-columns: repeat(auto-fit, minmax(200px, 1fr));
        gap: 0.75rem;
        padding: 0.75rem 1.25rem;
        background: var(--scion-bg-subtle);
        border-top: 1px solid var(--scion-border);
      }

      .meta-label {
        font-size: 0.6875rem;
        font-weight: 700;
        text-transform: uppercase;
        letter-spacing: 0.04em;
        color: var(--scion-text-muted);
        margin-bottom: 0.2rem;
      }

      .meta-value {
        font-size: var(--scion-font-size-xs);
        font-weight: 600;
        color: var(--scion-text);
        word-break: break-word;
      }

      .meta-sub {
        font-size: var(--scion-font-size-xs);
        color: var(--scion-text-muted);
        margin-top: 0.125rem;
      }

      .mono {
        font-family: var(--scion-font-mono);
        font-size: var(--scion-font-size-xs);
        background: var(--scion-surface);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius-sm);
        padding: 0.0625rem 0.35rem;
        color: var(--scion-text);
      }

      .detach-body {
        font-size: var(--scion-font-size-sm);
        color: var(--scion-text);
        line-height: 1.5;
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }
    `,
  ];

  protected override updated(changed: PropertyValues): void {
    if (changed.has('projectId') && this.projectId) {
      void this.loadBinding();
    }
  }

  public async loadBinding(): Promise<void> {
    if (!this.projectId) return;
    const gen = ++this.loadGeneration;
    this.loadError = null;
    try {
      const resp = await fetchProjectApp(this.projectId);
      if (gen !== this.loadGeneration) return;
      this.binding = resp?.binding ?? null;
      this.snapshot = resp?.snapshot ?? null;
      this.latest = resp?.latest ?? null;
      this.dispatchEvent(
        new CustomEvent('app-binding-state', {
          detail: { bound: Boolean(this.binding) },
          bubbles: true,
          composed: true,
        })
      );
    } catch (err) {
      if (gen !== this.loadGeneration) return;
      this.binding = null;
      this.loadError = err instanceof Error ? err.message : 'Failed to load application binding';
      this.dispatchEvent(
        new CustomEvent('app-binding-state', {
          detail: { bound: false },
          bubbles: true,
          composed: true,
        })
      );
    }
  }

  private get hasUpdateAvailable(): boolean {
    if (!this.binding || !this.latest?.commit) return false;
    return Boolean(this.binding.commit && this.latest.commit !== this.binding.commit);
  }

  private get isApplyIncomplete(): boolean {
    return Boolean(this.binding && this.binding.applyState !== 'ok');
  }

  private get canUpgrade(): boolean {
    return Boolean(this.canUpdate && this.binding && this.binding.sourceKind !== 'upload');
  }

  private get canRollback(): boolean {
    return Boolean(this.canUpdate && (this.binding?.history?.length ?? 0) > 0);
  }

  private async openDiffDialog(mode: AppDiffMode): Promise<void> {
    if (!this.diffDialogLoaded) {
      await import('./project-app-diff-dialog.js');
      this.diffDialogLoaded = true;
    }
    this.diffDialogMode = mode;
    this.diffDialogOpen = true;
  }

  private onDiffApplied(): void {
    void this.loadBinding();
    this.dispatchEvent(
      new CustomEvent('app-binding-changed', {
        bubbles: true,
        composed: true,
      })
    );
  }

  private openDetachDialog(): void {
    this.detachError = null;
    this.detachDialogOpen = true;
  }

  private onDetachHide(e: Event): void {
    if (e.target !== e.currentTarget) return;
    this.detachDialogOpen = false;
  }

  private async confirmDetach(): Promise<void> {
    if (!this.projectId || !this.binding) return;
    this.detaching = true;
    this.detachError = null;
    try {
      await detachProjectApp(this.projectId, this.binding.revision);
      const detachedName = this.binding.name;
      this.detachDialogOpen = false;
      this.binding = null;
      this.snapshot = null;
      this.latest = null;
      showToast(`Detached application ${detachedName}`, 'success');
      this.dispatchEvent(
        new CustomEvent('app-binding-state', {
          detail: { bound: false },
          bubbles: true,
          composed: true,
        })
      );
      this.dispatchEvent(
        new CustomEvent('app-binding-changed', {
          bubbles: true,
          composed: true,
        })
      );
    } catch (err) {
      this.detachError = err instanceof Error ? err.message : 'Failed to detach application';
    } finally {
      this.detaching = false;
    }
  }

  override render() {
    if (this.loadError) {
      return html`
        <sl-alert variant="danger" open style="margin-bottom: 1.25rem;" data-app-binding-load-error>
          <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
          <strong>Failed to load application binding:</strong> ${this.loadError}
        </sl-alert>
      `;
    }
    if (!this.binding) {
      return nothing;
    }

    const b = this.binding;
    const stateClass = this.isApplyIncomplete
      ? 'state-failed'
      : this.hasUpdateAvailable
        ? 'state-update'
        : 'state-ok';
    const applyBadgeVariant =
      b.applyState === 'ok' ? 'success' : b.applyState === 'applying' ? 'warning' : 'danger';

    return html`
      <div class="card ${stateClass}" data-app-binding-card>
        <div class="card-top">
          <div class="card-identity">
            <div class="app-icon">
              <sl-icon name="archive"></sl-icon>
            </div>
            <div>
              <div class="title-row">
                <span class="app-name" data-app-name>${b.name}</span>
                ${b.version
                  ? html`<sl-badge variant="primary" pill data-app-version>${b.version}</sl-badge>`
                  : nothing}
                ${this.hasUpdateAvailable
                  ? html`
                      <sl-badge variant="warning" pill data-update-available-badge>
                        <sl-icon name="arrow-up"></sl-icon>
                        Update available · ${shortCommit(this.latest?.commit)}
                      </sl-badge>
                    `
                  : nothing}
                <sl-badge variant=${applyBadgeVariant} pill data-app-apply-state>
                  apply_state: ${b.applyState}
                </sl-badge>
              </div>
              <div class="subtitle">
                Bound Scion
                Application${this.snapshot ? ` · ${this.snapshot.fileCount} snapshot files` : ''} ·
                rev ${b.revision}
              </div>
            </div>
          </div>

          ${this.canUpdate
            ? html`
                <div class="actions">
                  <sl-button
                    size="small"
                    variant=${this.isApplyIncomplete || this.hasUpdateAvailable
                      ? 'primary'
                      : 'default'}
                    ?disabled=${!this.canUpgrade}
                    @click=${() => void this.openDiffDialog('upgrade')}
                    data-app-upgrade-btn
                  >
                    <sl-icon slot="prefix" name="arrow-up"></sl-icon>
                    ${this.isApplyIncomplete ? 'Retry Upgrade' : 'Upgrade'}
                  </sl-button>
                  <sl-button
                    size="small"
                    ?disabled=${!this.canRollback}
                    @click=${() => void this.openDiffDialog('rollback')}
                    data-app-rollback-btn
                  >
                    <sl-icon slot="prefix" name="arrow-counterclockwise"></sl-icon>
                    Rollback
                  </sl-button>
                  <sl-button
                    size="small"
                    variant="danger"
                    outline
                    @click=${() => this.openDetachDialog()}
                    data-app-detach-btn
                  >
                    Detach
                  </sl-button>
                </div>
              `
            : nothing}
        </div>

        ${this.isApplyIncomplete
          ? html`
              <div class="failed-banner" data-app-apply-incomplete-banner>
                <sl-icon name="exclamation-triangle"></sl-icon>
                <span>
                  <strong>Agent launches paused:</strong> New agent create/start requests return
                  <code>409 app_apply_incomplete</code> until you retry the upgrade or roll back to
                  a retained snapshot. Running agents are unaffected.
                </span>
              </div>
            `
          : nothing}

        <div class="meta-grid">
          <div>
            <div class="meta-label">Source &amp; Ref</div>
            <div class="meta-value" data-app-source>
              ${b.sourceKind === 'upload' ? 'Uploaded archive (.tgz)' : b.sourceUrl || b.sourceKind}
            </div>
            ${b.ref
              ? html`<div class="meta-sub">Ref: <span class="mono">${b.ref}</span></div>`
              : b.sourceKind === 'upload'
                ? html`<div class="meta-sub">Pinned archive — no remote upgrade source</div>`
                : nothing}
          </div>

          <div>
            <div class="meta-label">Pinned Commit &amp; Snapshot</div>
            <div class="meta-value" data-app-commit>
              ${b.commit
                ? html`<span class="mono">${shortCommit(b.commit)}</span>`
                : html`<span class="mono">${shortDigest(b.digest)}</span>`}
            </div>
            <div class="meta-sub">${shortDigest(b.digest)}</div>
          </div>

          <div>
            <div class="meta-label">Agent Mount (Read-Only)</div>
            <div class="meta-value">
              <span class="mono">/scion-volumes/${b.mountName}</span>
            </div>
            <div class="meta-sub">
              <code>SCION_APP_DIR</code>${b.pathOnPath ? ' · bin/ appended to PATH' : ''}
            </div>
          </div>

          ${this.latest?.commit
            ? html`
                <div>
                  <div class="meta-label">Upstream Drift</div>
                  <div class="meta-value">
                    ${this.hasUpdateAvailable
                      ? html`Newer commit
                          <span class="mono">${shortCommit(this.latest.commit)}</span>`
                      : html`Up to date (${shortCommit(this.latest.commit)})`}
                  </div>
                  ${this.latest.checkedAt
                    ? html`<div class="meta-sub">Checked ${this.latest.checkedAt}</div>`
                    : nothing}
                </div>
              `
            : nothing}
        </div>
      </div>

      ${this.diffDialogLoaded
        ? html`
            <scion-project-app-diff-dialog
              ?open=${this.diffDialogOpen}
              .mode=${this.diffDialogMode}
              .projectId=${this.projectId}
              .binding=${this.binding}
              @close=${() => {
                this.diffDialogOpen = false;
              }}
              @app-binding-applied=${() => this.onDiffApplied()}
              @app-binding-stale=${() => void this.loadBinding()}
            ></scion-project-app-diff-dialog>
          `
        : nothing}

      <sl-dialog
        label="Detach Application?"
        ?open=${this.detachDialogOpen}
        @sl-hide=${(e: Event) => this.onDetachHide(e)}
        data-app-detach-dialog
      >
        <div class="detach-body">
          <p style="margin: 0;">
            Detaching removes the binding to <strong>${b.name}</strong> and clears
            <code>managed_by</code> on all app-managed resources in this project so you can edit
            them directly.
          </p>
          <p style="margin: 0; color: var(--scion-text-muted);">
            Running agents keep <code>/scion-volumes/${b.mountName}</code> until their next restart.
          </p>
          ${this.detachError
            ? html`
                <sl-alert variant="danger" open>
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.detachError}
                </sl-alert>
              `
            : nothing}
        </div>
        <sl-button slot="footer" @click=${() => (this.detachDialogOpen = false)}>Cancel</sl-button>
        <sl-button
          slot="footer"
          variant="danger"
          ?loading=${this.detaching}
          @click=${() => void this.confirmDetach()}
          data-confirm-detach-btn
        >
          Detach Application
        </sl-button>
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-project-app-binding-card': ScionProjectAppBindingCard;
  }
}
