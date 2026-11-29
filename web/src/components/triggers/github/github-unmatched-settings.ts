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
 * Unmatched-command reply settings section for the Project GitHub Automation tab (M5.3b).
 *
 * Saves via `PUT /api/v1/projects/{id}/trigger-sources/github` (`github_trigger.configure`).
 * Editability is driven solely by server signals (`_capabilities` on the settings
 * payload and HTTP 403 responses) — never client-side authz decisions.
 *
 * Gated on `githubTriggersEnabled()`: renders nothing and makes zero requests
 * while `hub.github_triggers` (or `hub.triggers`) is off.
 */

import { LitElement, html, css, nothing, type PropertyValues } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch, extractApiError } from '../../../client/api.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  githubTriggersEnabled,
} from '../../../utils/feature-flags.js';
import {
  MAX_UNMATCHED_COMMAND_TEXT_BYTES,
  canConfigureGitHubTriggerSettings,
  utf8ByteLength,
  type ProjectGitHubTriggerSettings,
} from './source-settings-types.js';

@customElement('scion-github-unmatched-settings')
export class ScionGithubUnmatchedSettings extends LitElement {
  @property({ type: String })
  projectId = '';

  @property({ type: String })
  appSlug = '';

  @property({ attribute: false })
  settings: ProjectGitHubTriggerSettings | null = null;

  @property({ type: Boolean })
  loading = false;

  @property({ type: String })
  loadError: string | null = null;

  @state() private enabled = false;
  @state() private draftReply = false;
  @state() private draftText = '';
  @state() private dirty = false;
  @state() private saving = false;
  @state() private saveError: string | null = null;
  @state() private savedNotice = false;
  @state() private lockedBy403 = false;

  private boundOnFlagsChanged = (): void => {
    const next = githubTriggersEnabled();
    if (next !== this.enabled) {
      this.enabled = next;
    }
  };

  static override styles = css`
    :host {
      display: block;
    }

    .section-card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1.25rem;
    }

    .card-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      flex-wrap: wrap;
      gap: 0.75rem;
      margin-bottom: 0.75rem;
    }

    .card-header-left {
      display: flex;
      align-items: center;
      flex-wrap: wrap;
      gap: 0.5rem;
    }

    .card-header h2 {
      margin: 0;
      font-size: 1.0625rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .card-header-actions {
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .settings-body {
      display: flex;
      flex-direction: column;
      gap: 0.875rem;
    }

    .toggle-row {
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
    }

    .field-help {
      margin: 0;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      line-height: 1.45;
    }

    .field-help code {
      font-family: var(--scion-font-mono);
      color: var(--scion-text);
    }

    .byte-meta {
      display: flex;
      justify-content: space-between;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      margin-top: 0.25rem;
    }

    .byte-meta.over-limit {
      color: var(--sl-color-danger-700);
      font-weight: 500;
    }

    .readonly-notice {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      padding: 0.625rem 0.875rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .saved-notice {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      font-size: 0.8125rem;
      color: var(--sl-color-success-700);
    }

    .loading-row {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      padding: 0.5rem 0;
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFlagsChanged);
    this.enabled = githubTriggersEnabled();
  }

  override disconnectedCallback(): void {
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFlagsChanged);
    super.disconnectedCallback();
  }

  override willUpdate(changed: PropertyValues): void {
    super.willUpdate(changed);
    if (changed.has('projectId')) {
      this.dirty = false;
      this.saveError = null;
      this.savedNotice = false;
      this.lockedBy403 = false;
    }
    if (changed.has('settings') && this.settings && !this.dirty) {
      this.draftReply = Boolean(this.settings.unmatched_command_reply);
      this.draftText = this.settings.unmatched_command_text ?? '';
    }
  }

  private get canConfigure(): boolean {
    return canConfigureGitHubTriggerSettings(this.settings, this.lockedBy403);
  }

  private get textBytes(): number {
    return utf8ByteLength(this.draftText);
  }

  private get isOverByteLimit(): boolean {
    return this.textBytes > MAX_UNMATCHED_COMMAND_TEXT_BYTES;
  }

  private get hasChanges(): boolean {
    if (!this.settings) return false;
    return (
      this.draftReply !== Boolean(this.settings.unmatched_command_reply) ||
      this.draftText !== (this.settings.unmatched_command_text ?? '')
    );
  }

  private handleToggleChange(checked: boolean): void {
    if (!this.canConfigure || this.saving) return;
    this.draftReply = checked;
    this.dirty = true;
    this.saveError = null;
    this.savedNotice = false;
  }

  private handleTextInput(value: string): void {
    if (!this.canConfigure || this.saving) return;
    this.draftText = value;
    this.dirty = true;
    this.saveError = null;
    this.savedNotice = false;
  }

  async save(): Promise<void> {
    if (!this.enabled || !this.projectId || !this.canConfigure || this.saving) return;
    if (this.isOverByteLimit) {
      this.saveError = `Custom guidance text must be at most ${MAX_UNMATCHED_COMMAND_TEXT_BYTES} bytes.`;
      return;
    }

    this.saving = true;
    this.saveError = null;
    this.savedNotice = false;

    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/trigger-sources/github`,
        {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            unmatched_command_reply: this.draftReply,
            unmatched_command_text: this.draftText,
          }),
          suppressAccessDeniedToast: true,
        }
      );

      if (!res.ok) {
        if (res.status === 403) {
          this.lockedBy403 = true;
          this.saveError =
            'You do not have permission to configure GitHub trigger settings for this project.';
          return;
        }
        this.saveError = await extractApiError(res, `HTTP ${res.status}`);
        return;
      }

      const updated = (await res.json()) as ProjectGitHubTriggerSettings;
      this.settings = updated;
      this.draftReply = Boolean(updated.unmatched_command_reply);
      this.draftText = updated.unmatched_command_text ?? '';
      this.dirty = false;
      this.savedNotice = true;
      this.dispatchEvent(
        new CustomEvent<{ settings: ProjectGitHubTriggerSettings }>(
          'github-trigger-settings-changed',
          {
            detail: { settings: updated },
            bubbles: true,
            composed: true,
          }
        )
      );
    } catch (err) {
      this.saveError = err instanceof Error ? err.message : 'Failed to save settings';
    } finally {
      this.saving = false;
    }
  }

  override render() {
    if (!this.enabled) {
      return nothing;
    }

    const canEdit = this.canConfigure;
    const mentionExample = this.appSlug ? `@${this.appSlug} /<command>` : '@<app> /<command>';
    const bytes = this.textBytes;
    const overLimit = this.isOverByteLimit;
    const canSave = canEdit && !this.saving && this.hasChanges && !overLimit;

    return html`
      <div class="section-card" data-testid="github-unmatched-settings">
        <div class="card-header">
          <div class="card-header-left">
            <h2>Unmatched commands</h2>
            ${!this.loading && this.settings && !canEdit
              ? html`<sl-badge variant="neutral" data-testid="unmatched-readonly-badge"
                  >Read-only</sl-badge
                >`
              : nothing}
          </div>
          <div class="card-header-actions">
            ${this.savedNotice
              ? html`<span class="saved-notice" data-testid="unmatched-saved-notice">
                  <sl-icon name="check-lg"></sl-icon>
                  Saved
                </span>`
              : nothing}
            ${canEdit
              ? html`
                  <sl-button
                    size="small"
                    variant="primary"
                    ?loading=${this.saving}
                    ?disabled=${!canSave}
                    data-testid="save-unmatched-settings-btn"
                    @click=${() => void this.save()}
                  >
                    Save
                  </sl-button>
                `
              : nothing}
          </div>
        </div>

        ${this.loadError
          ? html`
              <sl-alert variant="danger" open data-testid="unmatched-load-error">
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${this.loadError}
              </sl-alert>
            `
          : this.loading && !this.settings
            ? html`
                <div class="loading-row" data-testid="unmatched-loading">
                  <sl-spinner></sl-spinner>
                  <span>Loading unmatched-command settings...</span>
                </div>
              `
            : html`
                <div class="settings-body">
                  ${this.settings && !canEdit
                    ? html`
                        <div class="readonly-notice" data-testid="unmatched-readonly-notice">
                          <sl-icon name="info-circle"></sl-icon>
                          <span>
                            Read-only: you do not have permission to change unmatched-command
                            settings for this project.
                          </span>
                        </div>
                      `
                    : nothing}

                  <div class="toggle-row">
                    <sl-checkbox
                      size="small"
                      ?checked=${this.draftReply}
                      ?disabled=${!canEdit || this.saving}
                      data-testid="unmatched-reply-toggle"
                      @sl-change=${(e: Event) => {
                        this.handleToggleChange((e.target as HTMLInputElement).checked);
                      }}
                    >
                      Reply once when a comment mentions an unknown command
                    </sl-checkbox>
                    <p class="field-help" data-testid="unmatched-public-project-note">
                      When enabled, comments matching <code>${mentionExample}</code> that do not
                      match any command rule receive a fallback guidance reply (at most once per
                      minute per issue or PR).
                      <strong>The reply names this project publicly.</strong>
                    </p>
                  </div>

                  <div>
                    <sl-textarea
                      label="Additional reply text (optional)"
                      size="small"
                      rows="3"
                      placeholder="Optional note appended to the fallback reply..."
                      .value=${this.draftText}
                      ?disabled=${!canEdit || this.saving}
                      data-testid="unmatched-reply-text"
                      @sl-input=${(e: Event) => {
                        this.handleTextInput((e.target as HTMLTextAreaElement).value);
                      }}
                    ></sl-textarea>
                    <div
                      class="byte-meta ${overLimit ? 'over-limit' : ''}"
                      data-testid="unmatched-byte-counter"
                    >
                      <span>Appended to the fallback reply when enabled.</span>
                      <span>${bytes} / ${MAX_UNMATCHED_COMMAND_TEXT_BYTES} bytes</span>
                    </div>
                  </div>

                  ${this.saveError
                    ? html`
                        <sl-alert variant="danger" open data-testid="unmatched-save-error">
                          <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                          ${this.saveError}
                        </sl-alert>
                      `
                    : nothing}
                </div>
              `}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-github-unmatched-settings': ScionGithubUnmatchedSettings;
  }
}
