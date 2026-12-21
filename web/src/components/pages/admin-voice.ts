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
 *     provider allowlist, canonical Gemini defaults, and write-only management
 *     of the fixed system-owned Hub provider API key).
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, state } from 'lit/decorators.js';
import { apiFetch, extractApiError } from '../../client/api.js';
import type { AdminVoiceCatalogResponse, PresetVoice } from '../../shared/types.js';
import { setServerFlags, VOICE_MODE_FLAG } from '../../utils/feature-flags.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';

function formatVoiceOptionLabel(voice: PresetVoice): string {
  let label = voice.display_name || voice.id;
  if (voice.description) {
    label += ` — ${voice.description}`;
  }
  if (voice.locale) {
    label += ` (${voice.locale})`;
  }
  return label;
}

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
  gemini_voice: string;
  effective_gemini_voice: string;
  gemini_voice_source: string;
  effective_gemini_endpoint: string;
  gemini_endpoint_source: string;
  default_gemini_endpoint: string;
  custom_endpoint_operator_only: boolean;
  credential_status: string;
  credential_configured: boolean;
  system_secret_configured: boolean;
  gemini_credential_source: string;
  gemini_credential_ref: string;
  effective_gemini_credential_ref: string;
  credential_config_revision?: string;
  experiment_enabled: boolean;
  revision: number;
  restart_required: boolean;
  startup_only_notes: string[];
}

@customElement('scion-page-admin-voice')
export class ScionPageAdminVoice extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);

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
  @state() private geminiVoice = '';
  @state() private geminiApiKey = '';
  @state() private configSaving = false;
  @state() private configError: string | null = null;
  @state() private configSuccess: string | null = null;
  @state() private conflictNotice = false;

  // Confirmation dialogs
  @state() private confirmReplaceOpen = false;
  @state() private confirmClearOpen = false;
  @state() private confirmResetOpen = false;

  // Transient in-memory holder only while replace confirmation dialog is open.
  private pendingReplaceKey = '';

  // Preset voice catalog state (from /api/v1/admin/voice/voices)
  @state() private voiceCatalog: AdminVoiceCatalogResponse | null = null;
  @state() private catalogLoading = false;
  @state() private catalogRefreshing = false;
  @state() private catalogError: string | null = null;
  @state() private catalogRateLimited = false;
  @state() private voiceSearchQuery = '';

  static override styles = css`
    ${keyboardSafeDialogStyles}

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

    .credential-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
      margin-bottom: 0.5rem;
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

    .legacy-note {
      margin-top: 0.5rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      line-height: 1.45;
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

    .conflict-actions {
      margin-top: 0.5rem;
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

    .preset-voice-subsection {
      margin-top: 1.5rem;
      padding-top: 1.25rem;
      border-top: 1px solid var(--scion-border);
    }

    .subsection-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      margin-bottom: 0.5rem;
    }

    .subsection-header h3 {
      font-size: 0.9375rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0;
    }

    .voice-picker-controls {
      display: flex;
      flex-direction: column;
      gap: 0.875rem;
      margin-top: 0.75rem;
    }

    .catalog-loading {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      padding: 0.5rem 0;
    }

    .voice-state-note {
      padding: 0.75rem 1rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      margin: 0.75rem 0;
    }

    .voice-notice {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0.75rem 0 0 0;
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    void this.loadAll();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.geminiApiKey = '';
    this.pendingReplaceKey = '';
  }

  private async loadAll(): Promise<void> {
    this.loading = true;
    this.loadError = null;
    this.forbidden = false;
    this.conflictNotice = false;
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
      this.syncCatalogForConfig(voiceData);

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
    this.geminiVoice = data.gemini_voice ?? '';
    this.geminiApiKey = '';
    this.pendingReplaceKey = '';
  }

  private shouldLoadVoiceCatalog(cfg: AdminVoicePayload): boolean {
    return (
      cfg.effective_provider === 'gemini' &&
      cfg.credential_configured &&
      cfg.gemini_credential_source !== 'unconfigured'
    );
  }

  private syncCatalogForConfig(cfg: AdminVoicePayload): void {
    if (this.shouldLoadVoiceCatalog(cfg)) {
      void this.loadVoiceCatalog();
    } else {
      this.voiceCatalog = null;
      this.catalogError = null;
      this.catalogRateLimited = false;
      this.voiceSearchQuery = '';
    }
  }

  private async loadVoiceCatalog(): Promise<void> {
    this.catalogLoading = true;
    this.catalogError = null;
    this.catalogRateLimited = false;
    try {
      const res = await apiFetch('/api/v1/admin/voice/voices');
      if (res.status === 429) {
        this.catalogRateLimited = true;
        this.catalogError = await extractApiError(
          res,
          'Voice list requests are temporarily rate limited. Please try again shortly.'
        );
        return;
      }
      if (!res.ok) {
        this.catalogError = await extractApiError(
          res,
          'Unable to load preset voices from provider.'
        );
        return;
      }
      this.voiceCatalog = (await res.json()) as AdminVoiceCatalogResponse;
    } catch (err) {
      this.catalogError =
        err instanceof Error ? err.message : 'Unable to load preset voices from provider.';
    } finally {
      this.catalogLoading = false;
    }
  }

  private async handleRefreshCatalog(): Promise<void> {
    if (this.catalogRefreshing || this.catalogLoading) return;
    this.catalogRefreshing = true;
    this.catalogError = null;
    this.catalogRateLimited = false;
    try {
      const res = await apiFetch('/api/v1/admin/voice/voices/refresh', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({}),
      });
      if (res.status === 429) {
        this.catalogRateLimited = true;
        this.catalogError = await extractApiError(
          res,
          'Voice list refresh is temporarily rate limited. Please try again shortly.'
        );
        return;
      }
      if (!res.ok) {
        this.catalogError = await extractApiError(
          res,
          'Unable to refresh preset voices from provider.'
        );
        return;
      }
      this.voiceCatalog = (await res.json()) as AdminVoiceCatalogResponse;
    } catch (err) {
      this.catalogError =
        err instanceof Error ? err.message : 'Unable to refresh preset voices from provider.';
    } finally {
      this.catalogRefreshing = false;
    }
  }

  private handleVoiceSearchInput(e: Event): void {
    const target = e.target as { value?: string } | null;
    this.voiceSearchQuery = target?.value ?? '';
  }

  private handleVoiceSearchClear(): void {
    this.voiceSearchQuery = '';
  }

  private handleGeminiVoiceChange(e: Event): void {
    const target = e.target as { value?: string } | null;
    this.geminiVoice = target?.value ?? '';
    this.configError = null;
    this.configSuccess = null;
  }

  private getFilteredVoices(): PresetVoice[] {
    const voices = this.voiceCatalog?.voices ?? [];
    const q = this.voiceSearchQuery.trim().toLowerCase();
    if (!q) return voices;
    return voices.filter((v) => {
      const haystack = [v.display_name, v.id, v.description, v.locale, v.gender]
        .filter(Boolean)
        .join(' ')
        .toLowerCase();
      return haystack.includes(q);
    });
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

  private handleApiKeyInput(e: Event): void {
    const target = e.target as { value?: string } | null;
    this.geminiApiKey = target?.value ?? '';
    this.configError = null;
    this.configSuccess = null;
  }

  private clearApiKeyInput(): void {
    this.geminiApiKey = '';
    const input = this.shadowRoot?.querySelector('[data-voice-api-key-input]') as {
      value?: string;
    } | null;
    if (input) {
      input.value = '';
    }
  }

  private handleSaveClick(): void {
    if (!this.voiceConfig || this.configSaving) return;
    const submittedKey = this.geminiApiKey.trim();
    // Clear the input buffer and DOM control immediately on submission so the secret never lingers.
    this.clearApiKeyInput();

    if (submittedKey !== '' && this.voiceConfig.system_secret_configured) {
      this.pendingReplaceKey = submittedKey;
      this.confirmReplaceOpen = true;
      return;
    }

    const extra: Record<string, unknown> = {};
    if (submittedKey !== '') {
      extra.gemini_api_key = submittedKey;
    }
    void this.submitConfigPut(
      extra,
      submittedKey !== ''
        ? 'Hub Voice provider settings and API key saved and applied live.'
        : 'Hub Voice provider settings saved and applied live.'
    );
  }

  private handleConfirmReplace(): void {
    const key = this.pendingReplaceKey;
    this.pendingReplaceKey = '';
    this.confirmReplaceOpen = false;
    if (!key) return;
    void this.submitConfigPut(
      {
        gemini_api_key: key,
        confirm_secret_change: true,
      },
      'Hub Voice provider API key replaced and applied live. Active voice sessions have been closed.'
    );
  }

  private handleCancelReplace(): void {
    this.pendingReplaceKey = '';
    this.confirmReplaceOpen = false;
  }

  private handleConfirmClear(): void {
    this.confirmClearOpen = false;
    void this.submitConfigPut(
      {
        clear_gemini_api_key: true,
        confirm_secret_change: true,
      },
      'Hub Voice system API key cleared. Active voice sessions have been closed.'
    );
  }

  private async submitConfigPut(extra: Record<string, unknown>, successMsg: string): Promise<void> {
    if (!this.voiceConfig || this.configSaving) return;
    this.configSaving = true;
    this.configError = null;
    this.configSuccess = null;
    this.conflictNotice = false;
    try {
      const res = await apiFetch('/api/v1/admin/voice', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          provider: this.provider,
          gemini_model: this.geminiModel.trim(),
          gemini_voice: this.geminiVoice.trim(),
          expected_revision: this.voiceConfig.revision,
          ...extra,
        }),
      });
      if (!res.ok) {
        if (res.status === 409) {
          this.conflictNotice = true;
        }
        this.configError = await extractApiError(res, 'Failed to save Hub Voice settings.');
        return;
      }
      const data = (await res.json()) as AdminVoicePayload;
      this.applyVoicePayload(data);
      this.syncCatalogForConfig(data);
      this.configSuccess = successMsg;
    } catch (err) {
      this.configError = err instanceof Error ? err.message : 'Failed to save Hub Voice settings.';
    } finally {
      this.clearApiKeyInput();
      this.pendingReplaceKey = '';
      this.configSaving = false;
    }
  }

  private async handleConfirmReset(): Promise<void> {
    this.confirmResetOpen = false;
    if (!this.voiceConfig || this.configSaving) return;
    this.configSaving = true;
    this.configError = null;
    this.configSuccess = null;
    this.conflictNotice = false;
    try {
      const res = await apiFetch('/api/v1/admin/voice', {
        method: 'DELETE',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          expected_revision: this.voiceConfig.revision,
        }),
      });
      if (!res.ok) {
        if (res.status === 409) {
          this.conflictNotice = true;
        }
        this.configError = await extractApiError(res, 'Failed to reset Hub Voice settings.');
        return;
      }
      const data = (await res.json()) as AdminVoicePayload;
      this.applyVoicePayload(data);
      this.syncCatalogForConfig(data);
      this.configSuccess = 'Hub Voice provider settings reset to defaults.';
    } catch (err) {
      this.configError = err instanceof Error ? err.message : 'Failed to reset Hub Voice settings.';
    } finally {
      this.clearApiKeyInput();
      this.pendingReplaceKey = '';
      this.configSaving = false;
    }
  }

  private formatCredentialSource(cfg: AdminVoicePayload): string {
    switch (cfg.gemini_credential_source) {
      case 'system_secret':
        return 'Source: Hub system secret';
      case 'hub_secret':
        return `Source: Legacy Hub secret (${cfg.effective_gemini_credential_ref})`;
      case 'environment':
        return 'Source: Deployment environment (GEMINI_API_KEY)';
      default:
        return 'Source: None';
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
    const isConfigured = cfg
      ? cfg.credential_status === 'configured' || cfg.credential_configured
      : false;

    return html`
      <div class="page-header">
        <h1>Voice</h1>
        <p>
          Enable Voice Mode for this Hub and configure the server-side voice provider. Provider API
          keys are stored write-only in Hub internal secret storage and are never returned to
          clients.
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
                ? html`
                    <sl-alert variant="danger" open>
                      ${this.configError}
                      ${this.conflictNotice
                        ? html`
                            <div class="conflict-actions">
                              <sl-button
                                size="small"
                                variant="default"
                                data-action="reload-voice-settings"
                                @click=${() => void this.loadAll()}
                              >
                                Reload settings
                              </sl-button>
                            </div>
                          `
                        : nothing}
                    </sl-alert>
                  `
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
                <div class="credential-header">
                  <sl-badge
                    data-credential-status-badge
                    variant=${isConfigured ? 'success' : 'warning'}
                  >
                    ${isConfigured ? 'Configured' : 'Missing'}
                  </sl-badge>
                  <sl-badge data-credential-source-badge variant="neutral">
                    ${this.formatCredentialSource(cfg)}
                  </sl-badge>
                </div>

                <sl-input
                  data-voice-api-key-input
                  label="Gemini API key"
                  type="password"
                  password-toggle
                  autocomplete="new-password"
                  data-1p-ignore="true"
                  data-lpignore="true"
                  spellcheck="false"
                  placeholder=${cfg.system_secret_configured
                    ? '(configured — leave blank to keep current key)'
                    : 'Enter Gemini API key'}
                  help-text=${cfg.system_secret_configured
                    ? 'Write-only. Leave blank to keep the existing system-managed API key, or enter a new key to replace it.'
                    : 'Write-only. Stored exclusively in Hub internal secret storage and never displayed again.'}
                  .value=${this.geminiApiKey}
                  @sl-input=${this.handleApiKeyInput}
                ></sl-input>

                ${cfg.gemini_credential_source === 'hub_secret'
                  ? html`
                      <p class="legacy-note">
                        Currently using legacy Hub secret
                        <code>${cfg.effective_gemini_credential_ref}</code>. Saving an API key here
                        switches to the dedicated system-managed secret without modifying or
                        deleting the legacy shared secret.
                      </p>
                    `
                  : nothing}
              </div>

              ${this.renderDefaultPresetVoiceSubsection(cfg)}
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
                  data-action="save-voice-config"
                  ?loading=${this.configSaving}
                  ?disabled=${this.configSaving}
                  @click=${this.handleSaveClick}
                >
                  Save provider settings
                </sl-button>
                ${cfg.system_secret_configured
                  ? html`
                      <sl-button
                        variant="danger"
                        outline
                        data-action="clear-voice-api-key"
                        ?disabled=${this.configSaving}
                        @click=${() => {
                          this.confirmClearOpen = true;
                        }}
                      >
                        Clear API key
                      </sl-button>
                    `
                  : nothing}
                <sl-button
                  variant="default"
                  data-action="reset-voice-config"
                  ?disabled=${this.configSaving}
                  @click=${() => {
                    this.confirmResetOpen = true;
                  }}
                >
                  Reset to defaults
                </sl-button>
              </div>
            </div>

            <sl-dialog
              data-confirm-replace-dialog
              label="Replace Gemini API key?"
              ?open=${this.confirmReplaceOpen}
              @sl-after-hide=${(e: Event) => {
                if (e.target !== e.currentTarget) return;
                this.handleCancelReplace();
              }}
            >
              <p>
                Replacing the stored Gemini API key will immediately close any active Voice Mode
                sessions and apply the new key to subsequent sessions.
              </p>
              <sl-button
                slot="footer"
                variant="default"
                data-action="cancel-replace-key"
                @click=${this.handleCancelReplace}
              >
                Cancel
              </sl-button>
              <sl-button
                slot="footer"
                variant="primary"
                data-action="confirm-replace-key"
                @click=${this.handleConfirmReplace}
              >
                Replace API key
              </sl-button>
            </sl-dialog>

            <sl-dialog
              data-confirm-clear-dialog
              label="Clear Gemini API key?"
              ?open=${this.confirmClearOpen}
              @sl-after-hide=${(e: Event) => {
                if (e.target !== e.currentTarget) return;
                this.confirmClearOpen = false;
              }}
            >
              <p>
                Clearing the system-managed Gemini API key will immediately close any active Voice
                Mode sessions. New sessions will fall back to any legacy reference or deployment
                environment key, or fail closed if none is configured.
              </p>
              <sl-button
                slot="footer"
                variant="default"
                data-action="cancel-clear-key"
                @click=${() => {
                  this.confirmClearOpen = false;
                }}
              >
                Cancel
              </sl-button>
              <sl-button
                slot="footer"
                variant="danger"
                data-action="confirm-clear-key"
                @click=${this.handleConfirmClear}
              >
                Clear API key
              </sl-button>
            </sl-dialog>

            <sl-dialog
              data-confirm-reset-dialog
              label="Reset provider settings to defaults?"
              ?open=${this.confirmResetOpen}
              @sl-after-hide=${(e: Event) => {
                if (e.target !== e.currentTarget) return;
                this.confirmResetOpen = false;
              }}
            >
              <p>
                This resets the Hub Voice provider and model settings to defaults and closes active
                voice sessions. Any stored system-managed Gemini API key remains intact (use
                <strong>Clear API key</strong> to revoke it).
              </p>
              <sl-button
                slot="footer"
                variant="default"
                data-action="cancel-reset-config"
                @click=${() => {
                  this.confirmResetOpen = false;
                }}
              >
                Cancel
              </sl-button>
              <sl-button
                slot="footer"
                variant="primary"
                data-action="confirm-reset-config"
                @click=${() => void this.handleConfirmReset()}
              >
                Reset settings
              </sl-button>
            </sl-dialog>
          `
        : nothing}
    `;
  }

  private renderDefaultPresetVoiceSubsection(cfg: AdminVoicePayload) {
    const canLoadCatalog = this.shouldLoadVoiceCatalog(cfg);
    const catalog = this.voiceCatalog;
    const isMissingCredentials =
      !cfg.credential_configured ||
      cfg.gemini_credential_source === 'unconfigured' ||
      catalog?.status === 'missing_credentials';
    const allVoices = catalog?.voices ?? [];
    const filteredVoices = this.getFilteredVoices();
    const hasUnavailableSelection =
      Boolean(this.geminiVoice) && !allVoices.some((v) => v.id === this.geminiVoice);
    const catalogKnown = catalog?.status === 'ready' || catalog?.status === 'stale_cached';

    return html`
      <div class="preset-voice-subsection" data-section="default-preset-voice">
        <div class="subsection-header">
          <h3>Default Preset Voice</h3>
          ${canLoadCatalog
            ? html`
                <sl-button
                  size="small"
                  variant="default"
                  ?loading=${this.catalogRefreshing}
                  ?disabled=${this.catalogRefreshing || this.catalogLoading}
                  @click=${this.handleRefreshCatalog}
                >
                  <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                  Refresh voices
                </sl-button>
              `
            : nothing}
        </div>

        <div class="effective-meta">
          <span>
            Effective:
            <strong>${cfg.effective_gemini_voice || 'Provider default'}</strong>
          </span>
          <sl-badge variant="neutral">source: ${cfg.gemini_voice_source || 'default'}</sl-badge>
        </div>

        ${isMissingCredentials
          ? html`
              <div class="voice-state-note">
                Missing API key — configure a provider key above to load preset voices.
              </div>
            `
          : !canLoadCatalog
            ? html`
                <div class="voice-state-note">
                  Select Gemini Live as the Voice provider above to load preset voices.
                </div>
              `
            : html`
                ${this.catalogLoading && !catalog
                  ? html`
                      <div class="catalog-loading">
                        <sl-spinner></sl-spinner>
                        <span>Loading preset voices...</span>
                      </div>
                    `
                  : nothing}
                ${this.catalogRateLimited && this.catalogError
                  ? html`<sl-alert variant="warning" open>${this.catalogError}</sl-alert>`
                  : this.catalogError
                    ? html`<sl-alert variant="danger" open>${this.catalogError}</sl-alert>`
                    : nothing}
                ${catalog?.status === 'stale_cached'
                  ? html`
                      <sl-alert variant="warning" open>
                        Provider voice refresh failed; showing cached preset voices.
                        ${catalog.error_message ? ` ${catalog.error_message}` : ''}
                      </sl-alert>
                    `
                  : catalog?.status === 'fetch_failed'
                    ? html`
                        <sl-alert variant="danger" open>
                          ${catalog.error_message ||
                          'Unable to load preset voices from the provider.'}
                        </sl-alert>
                      `
                    : nothing}
                ${catalogKnown && cfg.effective_gemini_voice && !catalog.hub_voice_compatible
                  ? html`
                      <sl-alert variant="warning" open>
                        The saved Hub default voice (${cfg.effective_gemini_voice}) is not
                        compatible with the active provider/model. Sessions will fall back to
                        Provider default until updated.
                      </sl-alert>
                    `
                  : nothing}

                <div class="voice-picker-controls">
                  <sl-input
                    label="Filter voices"
                    placeholder="Search preset voices..."
                    clearable
                    .value=${this.voiceSearchQuery}
                    @sl-input=${this.handleVoiceSearchInput}
                    @sl-clear=${this.handleVoiceSearchClear}
                  ></sl-input>

                  <sl-select
                    label="Hub default voice"
                    .value=${this.geminiVoice}
                    @sl-change=${this.handleGeminiVoiceChange}
                  >
                    <sl-option value="">Provider default</sl-option>
                    ${filteredVoices.map(
                      (voice) => html`
                        <sl-option value=${voice.id}>${formatVoiceOptionLabel(voice)}</sl-option>
                      `
                    )}
                    ${hasUnavailableSelection
                      ? html`
                          <sl-option value=${this.geminiVoice}>
                            ${this.geminiVoice} (unavailable)
                          </sl-option>
                        `
                      : nothing}
                  </sl-select>
                </div>
              `}

        <p class="voice-notice">Hub default voice changes apply at the next voice session.</p>
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-admin-voice': ScionPageAdminVoice;
  }
}
