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
 * Admin -> Configuration -> Voice page (`<scion-page-admin-voice>`).
 *
 * Controls:
 *  1. Hub Voice Mode experiment (`hub.voice_mode`) via `/api/v1/admin/experiments`
 *     (the same single Hub gate shown in Operations Settings -> Experiments).
 *  2. Hub Voice provider configuration via `/api/v1/admin/voice` (closed
 *     provider allowlist, canonical Gemini defaults, server-side Hub-scoped
 *     credential reference name only — zero raw secret values).
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, state } from 'lit/decorators.js';
import { apiFetch, extractApiError } from '../../client/api.js';
import { setServerFlags, VOICE_MODE_FLAG } from '../../utils/feature-flags.js';

interface ExperimentEntry {
  name: string;
  layers: string[];
  default: boolean;
  override: boolean | null;
  enabled: boolean;
}

interface AdminExperimentsPayload {
  revision: number;
  experiments: ExperimentEntry[];
}

interface AdminVoicePayload {
  provider: string;
  effective_provider: string;
  provider_source: string;
  gemini_model: string;
  effective_gemini_model: string;
  gemini_model_source: string;
  default_gemini_model: string;
  effective_gemini_endpoint: string;
  gemini_endpoint_source: string;
  default_gemini_endpoint: string;
  custom_endpoint_operator_only: boolean;
  gemini_credential_ref: string;
  effective_gemini_credential_ref: string;
  gemini_credential_source: string;
  credential_configured: boolean;
  experiment_enabled: boolean;
  revision: number;
  restart_required: boolean;
  startup_only_notes: string[];
}

@customElement('scion-page-admin-voice')
export class ScionPageAdminVoice extends LitElement {
  @state() private loading = true;
  @state() private loadError: string | null = null;
  @state() private forbidden = false;

  // Experiment state (from /api/v1/admin/experiments)
  @state() private experimentEnabled = false;
  @state() private experimentRevision = 0;
  @state() private canManageExperiments = true;
  @state() private experimentSaving = false;
  @state() private experimentError: string | null = null;
  @state() private experimentSuccess: string | null = null;

  // Provider config state (from /api/v1/admin/voice)
  @state() private voiceConfig: AdminVoicePayload | null = null;
  @state() private provider = '';
  @state() private geminiModel = '';
  @state() private geminiCredentialRef = '';
  @state() private configSaving = false;
  @state() private configError: string | null = null;
  @state() private configSuccess: string | null = null;

  static override styles = css`
    :host {
      display: block;
    }

    .page-header {
      margin-bottom: 1.5rem;
    }

    .page-header h1 {
      font-size: 1.5rem;
      font-weight: 700;
      color: var(--scion-text);
      margin: 0 0 0.25rem 0;
    }

    .page-header p {
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      margin: 0;
    }

    .section-card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1.5rem;
      margin-bottom: 1.25rem;
    }

    .section-card h2 {
      font-size: 1.0625rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0 0 0.375rem 0;
    }

    .section-desc {
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      margin: 0 0 1rem 0;
      line-height: 1.5;
    }

    .toggle-row {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 1rem;
      padding: 0.75rem 1rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
    }

    .toggle-label {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .toggle-title {
      font-weight: 600;
      color: var(--scion-text);
    }

    .toggle-sub {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .field-group {
      margin-bottom: 1.25rem;
    }

    .effective-meta {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
      margin-top: 0.375rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .readonly-box {
      padding: 0.625rem 0.75rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      color: var(--scion-text);
      word-break: break-all;
    }

    .field-label {
      display: block;
      font-size: 0.875rem;
      font-weight: 500;
      color: var(--scion-text);
      margin-bottom: 0.375rem;
    }

    .notes-list {
      margin: 0.75rem 0 0 0;
      padding-left: 1.25rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      line-height: 1.5;
    }

    .actions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.75rem;
      margin-top: 1.25rem;
    }

    sl-alert {
      margin-bottom: 1rem;
    }

    .loading-state {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      color: var(--scion-text-muted);
      padding: 2rem 0;
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    void this.loadAll();
  }

  private async loadAll(): Promise<void> {
    this.loading = true;
    this.loadError = null;
    this.forbidden = false;
    try {
      const [voiceRes, expRes] = await Promise.all([
        apiFetch('/api/v1/admin/voice'),
        apiFetch('/api/v1/admin/experiments'),
      ]);

      if (voiceRes.status === 403) {
        this.forbidden = true;
        return;
      }
      if (!voiceRes.ok) {
        this.loadError = await extractApiError(voiceRes, 'Failed to load Hub Voice settings.');
        return;
      }
      const voiceData = (await voiceRes.json()) as AdminVoicePayload;
      this.applyVoicePayload(voiceData);

      if (expRes.ok) {
        const expData = (await expRes.json()) as AdminExperimentsPayload;
        this.canManageExperiments = true;
        this.applyExperimentsPayload(expData);
      } else {
        this.canManageExperiments = expRes.status !== 403;
        this.experimentEnabled = voiceData.experiment_enabled;
      }
    } catch (err) {
      this.loadError = err instanceof Error ? err.message : 'Failed to load Hub Voice settings.';
    } finally {
      this.loading = false;
    }
  }

  private applyVoicePayload(data: AdminVoicePayload): void {
    this.voiceConfig = data;
    this.provider = data.provider ?? '';
    this.geminiModel = data.gemini_model ?? '';
    this.geminiCredentialRef = data.gemini_credential_ref ?? '';
  }

  private applyExperimentsPayload(data: AdminExperimentsPayload): void {
    this.experimentRevision = data.revision;
    const entry = data.experiments?.find((e) => e.name === VOICE_MODE_FLAG);
    this.experimentEnabled = entry ? entry.enabled : false;
  }

  private syncClientFlags(data: AdminExperimentsPayload): void {
    const flags: Record<string, boolean> = {};
    for (const exp of data.experiments ?? []) {
      if (exp.layers.includes('web')) {
        flags[exp.name] = exp.enabled;
      }
    }
    setServerFlags(flags);
  }

  private async handleToggleExperiment(e: Event): Promise<void> {
    const target = e.target as { checked?: boolean } | null;
    if (this.experimentSaving || !this.canManageExperiments) {
      if (target) target.checked = this.experimentEnabled;
      return;
    }
    const desired = Boolean(target?.checked);
    this.experimentSaving = true;
    this.experimentError = null;
    this.experimentSuccess = null;

    try {
      const res = await apiFetch('/api/v1/admin/experiments', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          expected_revision: this.experimentRevision,
          overrides: { [VOICE_MODE_FLAG]: desired },
        }),
      });
      if (!res.ok) {
        if (target) target.checked = this.experimentEnabled;
        this.experimentError = await extractApiError(
          res,
          'Failed to update hub.voice_mode experiment.'
        );
        return;
      }
      const data = (await res.json()) as AdminExperimentsPayload;
      this.applyExperimentsPayload(data);
      this.syncClientFlags(data);
      this.experimentSuccess = desired
        ? 'Voice Mode enabled for this Hub.'
        : 'Voice Mode disabled. Active voice sessions have been closed.';
    } catch (err) {
      if (target) target.checked = this.experimentEnabled;
      this.experimentError =
        err instanceof Error ? err.message : 'Failed to update hub.voice_mode experiment.';
    } finally {
      this.experimentSaving = false;
    }
  }

  private handleProviderChange(e: Event): void {
    const target = e.target as { value?: string } | null;
    this.provider = target?.value ?? '';
    this.configError = null;
    this.configSuccess = null;
  }

  private handleModelInput(e: Event): void {
    const target = e.target as { value?: string } | null;
    this.geminiModel = target?.value ?? '';
    this.configError = null;
    this.configSuccess = null;
  }

  private handleCredentialRefInput(e: Event): void {
    const target = e.target as { value?: string } | null;
    this.geminiCredentialRef = target?.value ?? '';
    this.configError = null;
    this.configSuccess = null;
  }

  private async handleSaveConfig(): Promise<void> {
    if (!this.voiceConfig || this.configSaving) return;
    this.configSaving = true;
    this.configError = null;
    this.configSuccess = null;
    try {
      const res = await apiFetch('/api/v1/admin/voice', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          provider: this.provider,
          gemini_model: this.geminiModel.trim(),
          gemini_credential_ref: this.geminiCredentialRef.trim(),
          expected_revision: this.voiceConfig.revision,
        }),
      });
      if (!res.ok) {
        this.configError = await extractApiError(res, 'Failed to save Hub Voice settings.');
        return;
      }
      const data = (await res.json()) as AdminVoicePayload;
      this.applyVoicePayload(data);
      this.configSuccess = 'Hub Voice provider settings saved and applied live.';
    } catch (err) {
      this.configError = err instanceof Error ? err.message : 'Failed to save Hub Voice settings.';
    } finally {
      this.configSaving = false;
    }
  }

  private async handleResetConfig(): Promise<void> {
    if (!this.voiceConfig || this.configSaving) return;
    this.configSaving = true;
    this.configError = null;
    this.configSuccess = null;
    try {
      const res = await apiFetch('/api/v1/admin/voice', {
        method: 'DELETE',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          expected_revision: this.voiceConfig.revision,
        }),
      });
      if (!res.ok) {
        this.configError = await extractApiError(res, 'Failed to reset Hub Voice settings.');
        return;
      }
      const data = (await res.json()) as AdminVoicePayload;
      this.applyVoicePayload(data);
      this.configSuccess = 'Hub Voice provider settings reset to defaults.';
    } catch (err) {
      this.configError = err instanceof Error ? err.message : 'Failed to reset Hub Voice settings.';
    } finally {
      this.configSaving = false;
    }
  }

  override render() {
    if (this.loading) {
      return html`
        <div class="loading-state">
          <sl-spinner></sl-spinner>
          <span>Loading Hub Voice configuration...</span>
        </div>
      `;
    }

    if (this.forbidden) {
      return html`
        <sl-alert variant="danger" open>
          You do not have permission to view or modify Hub Voice settings.
        </sl-alert>
      `;
    }

    const cfg = this.voiceConfig;

    return html`
      <div class="page-header">
        <h1>Voice</h1>
        <p>
          Enable Voice Mode for this Hub and configure the server-side voice provider. Raw API keys
          are never stored here or returned to clients.
        </p>
      </div>

      ${this.loadError
        ? html`<sl-alert variant="danger" open>${this.loadError}</sl-alert>`
        : nothing}

      <div class="section-card">
        <h2>Hub Enablement</h2>
        <p class="section-desc">
          Controls the <code>hub.voice_mode</code> experiment gate (shared with Operations Settings
          &rarr; Experiments). When disabled, Voice endpoints remain closed and active sessions are
          terminated immediately.
        </p>

        ${this.experimentError
          ? html`<sl-alert variant="danger" open>${this.experimentError}</sl-alert>`
          : nothing}
        ${this.experimentSuccess
          ? html`<sl-alert variant="success" open>${this.experimentSuccess}</sl-alert>`
          : nothing}

        <div class="toggle-row">
          <div class="toggle-label">
            <span class="toggle-title">Enable Voice Mode (hub.voice_mode)</span>
            <span class="toggle-sub">
              ${this.experimentEnabled
                ? 'Voice Mode is enabled for authenticated human users on this Hub.'
                : 'Voice Mode is off (default). Microphone permissions remain disabled.'}
              ${!this.canManageExperiments
                ? ' (Read-only: requires hub.experiments.update permission to change.)'
                : ''}
            </span>
          </div>
          <sl-switch
            .checked=${this.experimentEnabled}
            ?checked=${this.experimentEnabled}
            ?disabled=${this.experimentSaving || !this.canManageExperiments}
            @sl-change=${this.handleToggleExperiment}
          >
            ${this.experimentEnabled ? 'Enabled' : 'Disabled'}
          </sl-switch>
        </div>
      </div>

      ${cfg
        ? html`
            <div class="section-card">
              <h2>Provider Configuration</h2>
              <p class="section-desc">
                Select the Hub Voice provider and optional overrides. Hub-managed settings take
                precedence over deploy-time environment variables and apply live.
              </p>

              ${this.configError
                ? html`<sl-alert variant="danger" open>${this.configError}</sl-alert>`
                : nothing}
              ${this.configSuccess
                ? html`<sl-alert variant="success" open>${this.configSuccess}</sl-alert>`
                : nothing}

              <div class="field-group">
                <sl-select
                  label="Voice provider"
                  .value=${this.provider}
                  @sl-change=${this.handleProviderChange}
                >
                  <sl-option value="">Unconfigured (fail closed)</sl-option>
                  <sl-option value="gemini">Gemini Live</sl-option>
                </sl-select>
                <div class="effective-meta">
                  <span
                    >Effective: <strong>${cfg.effective_provider || 'unconfigured'}</strong></span
                  >
                  <sl-badge variant="neutral">source: ${cfg.provider_source}</sl-badge>
                </div>
              </div>

              <div class="field-group">
                <sl-input
                  label="Gemini model"
                  placeholder=${cfg.default_gemini_model}
                  help-text="Leave blank to use the canonical default model."
                  .value=${this.geminiModel}
                  @sl-input=${this.handleModelInput}
                ></sl-input>
                <div class="effective-meta">
                  <span>Effective: <strong>${cfg.effective_gemini_model}</strong></span>
                  <sl-badge variant="neutral">source: ${cfg.gemini_model_source}</sl-badge>
                </div>
              </div>

              <div class="field-group">
                <span class="field-label">Effective Gemini endpoint (operator-controlled)</span>
                <div class="readonly-box">${cfg.effective_gemini_endpoint}</div>
                <div class="effective-meta">
                  <sl-badge variant="neutral">source: ${cfg.gemini_endpoint_source}</sl-badge>
                  <span>
                    Uses the canonical Gemini Live wss:// endpoint by default. Custom endpoint
                    overrides are deploy-time operator-only.
                  </span>
                </div>
              </div>

              <div class="field-group">
                <sl-input
                  label="Hub credential reference"
                  placeholder="e.g. VOICE_GEMINI_API_KEY"
                  help-text="Server-side Hub-scoped secret reference name only. Never enter a raw API key."
                  .value=${this.geminiCredentialRef}
                  @sl-input=${this.handleCredentialRefInput}
                ></sl-input>
                <div class="effective-meta">
                  <span>
                    Effective ref:
                    <strong>${cfg.effective_gemini_credential_ref || 'none'}</strong>
                  </span>
                  <sl-badge variant="neutral">source: ${cfg.gemini_credential_source}</sl-badge>
                  <sl-badge variant=${cfg.credential_configured ? 'success' : 'warning'}>
                    ${cfg.credential_configured
                      ? 'Credential resolved'
                      : 'Credential not configured'}
                  </sl-badge>
                </div>
              </div>

              ${cfg.startup_only_notes?.length
                ? html`
                    <ul class="notes-list">
                      ${cfg.startup_only_notes.map((note) => html`<li>${note}</li>`)}
                    </ul>
                  `
                : nothing}

              <div class="actions">
                <sl-button
                  variant="primary"
                  ?loading=${this.configSaving}
                  ?disabled=${this.configSaving}
                  @click=${this.handleSaveConfig}
                >
                  Save provider settings
                </sl-button>
                <sl-button
                  variant="default"
                  ?disabled=${this.configSaving}
                  @click=${this.handleResetConfig}
                >
                  Reset to defaults
                </sl-button>
              </div>
            </div>
          `
        : nothing}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-admin-voice': ScionPageAdminVoice;
  }
}
