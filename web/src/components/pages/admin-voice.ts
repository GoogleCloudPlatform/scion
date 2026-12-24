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
 *     provider allowlist: Unconfigured, Gemini Live, OpenAI Realtime;
 *     provider-scoped model/voice/endpoint metadata; isolated write-only
 *     management of system-owned Hub provider API keys).
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, state } from 'lit/decorators.js';
import { apiFetch, extractApiError } from '../../client/api.js';
import { VOICE_PROVIDER_REFRESH_EVENT } from '../../client/voice-provider-status.js';
import type { AdminVoiceCatalogResponse, PresetVoice } from '../../shared/types.js';
import { setServerFlags, VOICE_MODE_FLAG } from '../../utils/feature-flags.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';

type ConfiguredVoiceProvider = 'gemini' | 'openai';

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

function formatProviderDisplayName(provider: string): string {
  switch (provider) {
    case 'gemini':
      return 'Gemini Live';
    case 'openai':
      return 'OpenAI Realtime';
    case 'simulator':
      return 'Simulator (environment)';
    default:
      return 'Unconfigured (fail closed)';
  }
}

function formatProviderShortName(provider: ConfiguredVoiceProvider): string {
  return provider === 'openai' ? 'OpenAI' : 'Gemini';
}

function isConfiguredProvider(provider: string): provider is ConfiguredVoiceProvider {
  return provider === 'gemini' || provider === 'openai';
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
  openai_model?: string;
  effective_openai_model?: string;
  openai_model_source?: string;
  default_openai_model?: string;
  openai_voice?: string;
  effective_openai_voice?: string;
  openai_voice_source?: string;
  effective_openai_endpoint?: string;
  openai_endpoint_source?: string;
  default_openai_endpoint?: string;
  custom_endpoint_operator_only: boolean;
  credential_status: string;
  credential_configured: boolean;
  system_secret_configured: boolean;
  gemini_credential_source: string;
  gemini_credential_ref: string;
  effective_gemini_credential_ref: string;
  openai_credential_status?: string;
  openai_credential_configured?: boolean;
  openai_system_secret_configured?: boolean;
  openai_credential_source?: string;
  credential_config_revision?: string;
  experiment_enabled: boolean;
  reply_renderer_experiment_enabled?: boolean;
  reply_renderer_provider?: string;
  effective_reply_renderer_provider?: string;
  reply_renderer_provider_source?: string;
  reply_renderer_gemini_model?: string;
  effective_reply_renderer_gemini_model?: string;
  reply_renderer_gemini_model_source?: string;
  effective_reply_renderer_gemini_endpoint?: string;
  reply_renderer_gemini_endpoint_source?: string;
  reply_renderer_gemini_credential_configured?: boolean;
  reply_renderer_gemini_system_secret_configured?: boolean;
  reply_renderer_gemini_credential_source?: string;
  reply_renderer_openai_model?: string;
  effective_reply_renderer_openai_model?: string;
  reply_renderer_openai_model_source?: string;
  effective_reply_renderer_openai_endpoint?: string;
  reply_renderer_openai_endpoint_source?: string;
  reply_renderer_openai_credential_configured?: boolean;
  reply_renderer_openai_system_secret_configured?: boolean;
  reply_renderer_openai_credential_source?: string;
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
  @state() private openaiModel = '';
  @state() private openaiVoice = '';
  @state() private draftApiKey = '';
  @state() private replyRendererProvider = '';
  @state() private replyRendererGeminiModel = '';
  @state() private replyRendererOpenAIModel = '';
  @state() private draftReplyRendererApiKey = '';
  @state() private confirmClearReplyRendererOpen = false;
  @state() private confirmSaveReplyRendererOpen = false;
  private pendingReplyRendererReplaceKey = '';
  private pendingReplyRendererNeedsSecretConfirm = false;
  @state() private configSaving = false;
  @state() private configError: string | null = null;
  @state() private configSuccess: string | null = null;
  @state() private conflictNotice = false;

  // Confirmation dialogs
  @state() private confirmSaveOpen = false;
  @state() private confirmClearOpen = false;
  @state() private confirmResetOpen = false;

  // Transient in-memory holder only while save/replace confirmation dialog is open.
  private pendingReplaceKey = '';
  private pendingSaveNeedsSecretConfirm = false;

  // Preset voice catalog state (from /api/v1/admin/voice/voices)
  @state() private voiceCatalog: AdminVoiceCatalogResponse | null = null;
  @state() private catalogLoading = false;
  @state() private catalogRefreshing = false;
  @state() private catalogError: string | null = null;
  @state() private catalogRateLimited = false;
  @state() private voiceSearchQuery = '';
  private catalogRequestSeq = 0;
  private catalogLoadSeq = 0;
  private catalogRefreshSeq = 0;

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

    .section-heading-row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      margin-bottom: 0.375rem;
    }

    .section-card h2 {
      font-size: 1.0625rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0;
    }

    .section-desc {
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      margin: 0 0 1rem 0;
      line-height: 1.5;
    }

    .active-summary-strip {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(11rem, 1fr));
      gap: 0.75rem;
      padding: 0.875rem 1rem;
      margin-bottom: 1.25rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
    }

    .summary-item {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
      min-width: 0;
    }

    .summary-label {
      font-size: 0.75rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.03em;
      color: var(--scion-text-muted);
    }

    .summary-value {
      font-size: 0.875rem;
      font-weight: 600;
      color: var(--scion-text);
      word-break: break-word;
    }

    .summary-badges {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.375rem;
    }

    .summary-note {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      line-height: 1.35;
    }

    .toggle-row {
      display: flex;
      flex-wrap: wrap;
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

    @media (max-width: 640px) {
      .section-card {
        padding: 1rem;
      }

      .actions sl-button {
        width: 100%;
      }
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    void this.loadAll();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.clearApiKeyInput();
    this.pendingReplaceKey = '';
    this.pendingSaveNeedsSecretConfirm = false;
    this.catalogRequestSeq++;
    this.catalogLoadSeq++;
    this.catalogRefreshSeq++;
    this.catalogLoading = false;
    this.catalogRefreshing = false;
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
      this.syncCatalogForDraftProvider();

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
    this.openaiModel = data.openai_model ?? '';
    this.openaiVoice = data.openai_voice ?? '';
    this.replyRendererProvider = data.reply_renderer_provider ?? '';
    this.replyRendererGeminiModel = data.reply_renderer_gemini_model ?? '';
    this.replyRendererOpenAIModel = data.reply_renderer_openai_model ?? '';
    this.clearApiKeyInput();
    this.clearReplyRendererApiKeyInput();
    this.pendingReplaceKey = '';
    this.pendingSaveNeedsSecretConfirm = false;
    this.pendingReplyRendererReplaceKey = '';
    this.pendingReplyRendererNeedsSecretConfirm = false;
  }

  private isReplyRendererCredentialConfigured(
    cfg: AdminVoicePayload,
    provider: ConfiguredVoiceProvider
  ): boolean {
    return provider === 'openai'
      ? Boolean(cfg.reply_renderer_openai_credential_configured)
      : Boolean(cfg.reply_renderer_gemini_credential_configured);
  }

  private isReplyRendererSystemSecretConfigured(
    cfg: AdminVoicePayload,
    provider: ConfiguredVoiceProvider
  ): boolean {
    return provider === 'openai'
      ? Boolean(cfg.reply_renderer_openai_system_secret_configured)
      : Boolean(cfg.reply_renderer_gemini_system_secret_configured);
  }

  private formatReplyRendererCredentialSource(
    cfg: AdminVoicePayload,
    provider: ConfiguredVoiceProvider
  ): string {
    const src =
      provider === 'openai'
        ? cfg.reply_renderer_openai_credential_source
        : cfg.reply_renderer_gemini_credential_source;
    switch (src) {
      case 'system_secret':
        return 'Source: Hub system secret';
      case 'environment':
        return provider === 'openai'
          ? 'Source: Deployment environment (SCION_HUB_VOICE_REPLY_RENDERER_OPENAI_API_KEY)'
          : 'Source: Deployment environment (SCION_HUB_VOICE_REPLY_RENDERER_GEMINI_API_KEY)';
      default:
        return 'Source: None';
    }
  }

  private handleReplyRendererProviderChange(e: Event): void {
    const target = e.target as { value?: string } | null;
    const nextProvider = target?.value ?? '';
    if (nextProvider === this.replyRendererProvider) return;
    // Immediately clear draft key so one provider's key can never be submitted to another.
    this.clearReplyRendererApiKeyInput();
    this.pendingReplyRendererReplaceKey = '';
    this.pendingReplyRendererNeedsSecretConfirm = false;
    this.replyRendererProvider = nextProvider;
    this.configError = null;
    this.configSuccess = null;
  }

  private handleReplyRendererModelInput(e: Event): void {
    const target = e.target as { value?: string } | null;
    const val = target?.value ?? '';
    if (this.replyRendererProvider === 'openai') {
      this.replyRendererOpenAIModel = val;
    } else if (this.replyRendererProvider === 'gemini') {
      this.replyRendererGeminiModel = val;
    }
    this.configError = null;
    this.configSuccess = null;
  }

  private handleReplyRendererApiKeyInput(e: Event): void {
    const target = e.target as { value?: string } | null;
    this.draftReplyRendererApiKey = target?.value ?? '';
    this.configError = null;
    this.configSuccess = null;
  }

  private clearReplyRendererApiKeyInput(): void {
    this.draftReplyRendererApiKey = '';
    const input = this.shadowRoot?.querySelector('[data-reply-renderer-api-key-input]') as {
      value?: string;
    } | null;
    if (input) {
      input.value = '';
    }
  }

  private handleSaveReplyRendererClick(): void {
    if (!this.voiceConfig || this.configSaving) return;
    const cfg = this.voiceConfig;
    const draftProvider = isConfiguredProvider(this.replyRendererProvider)
      ? this.replyRendererProvider
      : null;
    const submittedKey = draftProvider ? this.draftReplyRendererApiKey.trim() : '';
    this.clearReplyRendererApiKeyInput();

    const replacingSecret =
      submittedKey !== '' &&
      draftProvider !== null &&
      this.isReplyRendererSystemSecretConfigured(cfg, draftProvider);
    const activeProviderExists = Boolean(cfg.effective_provider);

    if (replacingSecret || activeProviderExists) {
      this.pendingReplyRendererReplaceKey = submittedKey;
      this.pendingReplyRendererNeedsSecretConfirm = replacingSecret;
      this.confirmSaveReplyRendererOpen = true;
      return;
    }

    const extra: Record<string, unknown> = {
      reply_renderer_provider: this.replyRendererProvider,
      reply_renderer_gemini_model: this.replyRendererGeminiModel.trim(),
      reply_renderer_openai_model: this.replyRendererOpenAIModel.trim(),
    };
    if (submittedKey !== '' && draftProvider) {
      extra[
        draftProvider === 'openai'
          ? 'reply_renderer_openai_api_key'
          : 'reply_renderer_gemini_api_key'
      ] = submittedKey;
    }
    void this.submitConfigPut(
      extra,
      submittedKey !== ''
        ? 'Reply summary text model settings and API key saved.'
        : 'Reply summary text model settings saved.'
    );
  }

  private handleConfirmSaveReplyRenderer(): void {
    const key = this.pendingReplyRendererReplaceKey;
    const needsSecretConfirm = this.pendingReplyRendererNeedsSecretConfirm;
    this.pendingReplyRendererReplaceKey = '';
    this.pendingReplyRendererNeedsSecretConfirm = false;
    this.confirmSaveReplyRendererOpen = false;

    const draftProvider = isConfiguredProvider(this.replyRendererProvider)
      ? this.replyRendererProvider
      : null;
    const extra: Record<string, unknown> = {
      reply_renderer_provider: this.replyRendererProvider,
      reply_renderer_gemini_model: this.replyRendererGeminiModel.trim(),
      reply_renderer_openai_model: this.replyRendererOpenAIModel.trim(),
    };
    if (key !== '' && draftProvider) {
      extra[
        draftProvider === 'openai'
          ? 'reply_renderer_openai_api_key'
          : 'reply_renderer_gemini_api_key'
      ] = key;
    }
    if (needsSecretConfirm) {
      extra.confirm_secret_change = true;
    }
    void this.submitConfigPut(
      extra,
      'Reply summary text model settings saved. Active voice sessions have been closed.'
    );
  }

  private handleConfirmClearReplyRendererKey(): void {
    this.confirmClearReplyRendererOpen = false;
    if (!isConfiguredProvider(this.replyRendererProvider)) return;
    const targetProvider = this.replyRendererProvider;
    const providerLabel = formatProviderShortName(targetProvider);
    void this.submitConfigPut(
      {
        [targetProvider === 'openai'
          ? 'clear_reply_renderer_openai_api_key'
          : 'clear_reply_renderer_gemini_api_key']: true,
        confirm_secret_change: true,
      },
      `Reply summary ${providerLabel} API key cleared. Active voice sessions have been closed.`
    );
  }

  private renderReplyRendererSection(cfg: AdminVoicePayload) {
    if (!cfg.experiment_enabled) return nothing;
    const draftProvider = isConfiguredProvider(this.replyRendererProvider)
      ? this.replyRendererProvider
      : null;
    const isOpenAI = draftProvider === 'openai';
    const providerLabel = draftProvider ? formatProviderShortName(draftProvider) : '';
    const modelValue = isOpenAI ? this.replyRendererOpenAIModel : this.replyRendererGeminiModel;
    const effectiveModel = isOpenAI
      ? (cfg.effective_reply_renderer_openai_model ?? '')
      : (cfg.effective_reply_renderer_gemini_model ?? '');
    const modelSource = isOpenAI
      ? (cfg.reply_renderer_openai_model_source ?? 'none')
      : (cfg.reply_renderer_gemini_model_source ?? 'none');
    const credConfigured = draftProvider
      ? this.isReplyRendererCredentialConfigured(cfg, draftProvider)
      : false;
    const sysSecretConfigured = draftProvider
      ? this.isReplyRendererSystemSecretConfigured(cfg, draftProvider)
      : false;
    const credSource = draftProvider
      ? this.formatReplyRendererCredentialSource(cfg, draftProvider)
      : 'Source: None';

    return html`
      <div class="section-card" data-reply-renderer-section>
        <div class="section-heading-row">
          <h2>Reply summary text model</h2>
        </div>
        <p class="section-desc">
          Optionally configure a separate text-only model for single-reply spoken summaries when
          Voice Mode is enabled. Requires an explicit provider, model, and dedicated summary API key
          — missing any of these keeps summary rendering off with no default model and no fallback
          to live Voice provider credentials.
        </p>

        <div class="field-group">
          <sl-select
            data-reply-renderer-provider-select
            label="Summary text provider"
            .value=${this.replyRendererProvider}
            @sl-change=${this.handleReplyRendererProviderChange}
          >
            <sl-option value="">Off (use sanitized full reply)</sl-option>
            <sl-option value="gemini">Gemini</sl-option>
            <sl-option value="openai">OpenAI</sl-option>
          </sl-select>
        </div>

        ${draftProvider
          ? html`
              <div class="field-group">
                <sl-input
                  data-reply-renderer-model-input
                  label="${providerLabel} text model"
                  placeholder="No default — enter a model ID"
                  .value=${modelValue}
                  @sl-input=${this.handleReplyRendererModelInput}
                ></sl-input>
                <div class="field-meta">
                  <span>Effective: ${effectiveModel || 'Unconfigured (fails closed)'}</span>
                  <sl-badge variant="neutral">source: ${modelSource}</sl-badge>
                </div>
              </div>

              <div class="field-group">
                <sl-input
                  data-reply-renderer-api-key-input
                  type="password"
                  password-toggle
                  autocomplete="off"
                  label="${providerLabel} summary API key (write-only)"
                  placeholder=${sysSecretConfigured
                    ? 'Enter a new key to replace the stored summary key'
                    : 'Enter dedicated text API key'}
                  .value=${this.draftReplyRendererApiKey}
                  @sl-input=${this.handleReplyRendererApiKeyInput}
                ></sl-input>
                <div class="field-meta">
                  <sl-badge variant=${credConfigured ? 'success' : 'warning'}>
                    ${credConfigured ? 'Configured' : 'Missing'}
                  </sl-badge>
                  <sl-badge variant="neutral">${credSource}</sl-badge>
                  <span class="summary-note">Key presence only — not connection-tested</span>
                </div>
              </div>
            `
          : html`
              <div class="voice-state-note" data-reply-renderer-off-note>
                Reply summary text model is off. Single replies use the deterministic sanitized full
                reply.
              </div>
            `}

        <div class="actions">
          <sl-button
            variant="primary"
            data-action="save-reply-renderer-config"
            ?loading=${this.configSaving}
            ?disabled=${this.configSaving}
            @click=${this.handleSaveReplyRendererClick}
          >
            Save summary model settings
          </sl-button>
          ${draftProvider && sysSecretConfigured
            ? html`
                <sl-button
                  variant="danger"
                  outline
                  data-action="clear-reply-renderer-api-key"
                  ?disabled=${this.configSaving}
                  @click=${() => {
                    this.confirmClearReplyRendererOpen = true;
                  }}
                >
                  Clear ${providerLabel} summary API key
                </sl-button>
              `
            : nothing}
        </div>
      </div>

      <sl-dialog
        data-confirm-save-reply-renderer-dialog
        label="Save reply summary model settings?"
        ?open=${this.confirmSaveReplyRendererOpen}
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.confirmSaveReplyRendererOpen = false;
          this.pendingReplyRendererReplaceKey = '';
          this.pendingReplyRendererNeedsSecretConfirm = false;
          this.focusActionButton('save-reply-renderer-config');
        }}
      >
        <p>
          Saving reply summary text model settings closes active voice sessions. People can
          reconnect with the microphone.
        </p>
        <sl-button
          slot="footer"
          variant="default"
          data-action="cancel-save-reply-renderer"
          @click=${() => {
            this.confirmSaveReplyRendererOpen = false;
          }}
        >
          Cancel
        </sl-button>
        <sl-button
          slot="footer"
          variant="primary"
          data-action="confirm-save-reply-renderer"
          @click=${this.handleConfirmSaveReplyRenderer}
        >
          Save settings
        </sl-button>
      </sl-dialog>

      <sl-dialog
        data-confirm-clear-reply-renderer-dialog
        label="Clear ${providerLabel} summary API key?"
        ?open=${this.confirmClearReplyRendererOpen}
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.confirmClearReplyRendererOpen = false;
          this.focusActionButton('clear-reply-renderer-api-key');
        }}
      >
        <p>
          This removes the stored ${providerLabel} summary text API key and closes active voice
          sessions. Realtime voice credentials are unaffected.
        </p>
        <sl-button
          slot="footer"
          variant="default"
          data-action="cancel-clear-reply-renderer-key"
          @click=${() => {
            this.confirmClearReplyRendererOpen = false;
          }}
        >
          Cancel
        </sl-button>
        <sl-button
          slot="footer"
          variant="danger"
          data-action="confirm-clear-reply-renderer-key"
          @click=${this.handleConfirmClearReplyRendererKey}
        >
          Clear API key
        </sl-button>
      </sl-dialog>
    `;
  }

  private isProviderCredentialConfigured(
    cfg: AdminVoicePayload,
    provider: ConfiguredVoiceProvider
  ): boolean {
    if (provider === 'openai') {
      return (
        cfg.openai_credential_status === 'configured' || Boolean(cfg.openai_credential_configured)
      );
    }
    return cfg.credential_status === 'configured' || cfg.credential_configured;
  }

  private isProviderSystemSecretConfigured(
    cfg: AdminVoicePayload,
    provider: ConfiguredVoiceProvider
  ): boolean {
    return provider === 'openai'
      ? Boolean(cfg.openai_system_secret_configured)
      : cfg.system_secret_configured;
  }

  private formatProviderCredentialSource(
    cfg: AdminVoicePayload,
    provider: ConfiguredVoiceProvider
  ): string {
    if (provider === 'openai') {
      switch (cfg.openai_credential_source) {
        case 'system_secret':
          return 'Source: Hub system secret';
        case 'environment':
          return 'Source: Deployment environment (OPENAI_API_KEY)';
        default:
          return 'Source: None';
      }
    }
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

  private getDraftModel(provider: ConfiguredVoiceProvider): string {
    return provider === 'openai' ? this.openaiModel.trim() : this.geminiModel.trim();
  }

  private getDraftVoice(provider: ConfiguredVoiceProvider): string {
    return provider === 'openai' ? this.openaiVoice : this.geminiVoice;
  }

  private getEffectiveVoice(cfg: AdminVoicePayload, provider: ConfiguredVoiceProvider): string {
    return provider === 'openai' ? (cfg.effective_openai_voice ?? '') : cfg.effective_gemini_voice;
  }

  private getVoiceSource(cfg: AdminVoicePayload, provider: ConfiguredVoiceProvider): string {
    return provider === 'openai'
      ? cfg.openai_voice_source || 'default'
      : cfg.gemini_voice_source || 'default';
  }

  private shouldLoadCatalogForDraft(cfg: AdminVoicePayload, draftProvider: string): boolean {
    if (draftProvider === 'openai') {
      return true;
    }
    if (draftProvider === 'gemini') {
      return cfg.credential_configured && cfg.gemini_credential_source !== 'unconfigured';
    }
    return false;
  }

  private syncCatalogForDraftProvider(): void {
    const cfg = this.voiceConfig;
    this.catalogRefreshSeq++;
    this.catalogRefreshing = false;
    if (!cfg || !isConfiguredProvider(this.provider)) {
      this.catalogRequestSeq++;
      this.catalogLoadSeq++;
      this.catalogLoading = false;
      this.voiceCatalog = null;
      this.catalogError = null;
      this.catalogRateLimited = false;
      this.voiceSearchQuery = '';
      return;
    }

    if (this.shouldLoadCatalogForDraft(cfg, this.provider)) {
      void this.loadVoiceCatalog(this.provider);
    } else {
      this.catalogRequestSeq++;
      this.catalogLoadSeq++;
      this.catalogLoading = false;
      this.voiceCatalog = null;
      this.catalogError = null;
      this.catalogRateLimited = false;
      this.voiceSearchQuery = '';
    }
  }

  private async loadVoiceCatalog(targetProvider: ConfiguredVoiceProvider): Promise<void> {
    const seq = ++this.catalogRequestSeq;
    const loadSeq = ++this.catalogLoadSeq;
    this.catalogRefreshSeq++;
    this.catalogRefreshing = false;
    this.catalogLoading = true;
    this.catalogError = null;
    this.catalogRateLimited = false;
    this.voiceCatalog = null;

    const params = new URLSearchParams({ provider: targetProvider });
    const draftModel = this.getDraftModel(targetProvider);
    if (draftModel) {
      params.set('model', draftModel);
    }

    try {
      const res = await apiFetch(`/api/v1/admin/voice/voices?${params.toString()}`);
      if (seq !== this.catalogRequestSeq || this.provider !== targetProvider) return;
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
      const data = (await res.json()) as AdminVoiceCatalogResponse;
      if (seq !== this.catalogRequestSeq || this.provider !== targetProvider) return;
      if (data.provider && data.provider !== targetProvider) return;
      this.voiceCatalog = data;
    } catch (err) {
      if (seq !== this.catalogRequestSeq || this.provider !== targetProvider) return;
      this.catalogError =
        err instanceof Error ? err.message : 'Unable to load preset voices from provider.';
    } finally {
      if (loadSeq === this.catalogLoadSeq) {
        this.catalogLoading = false;
      }
    }
  }

  private async handleRefreshCatalog(): Promise<void> {
    if (this.catalogRefreshing || this.catalogLoading || !isConfiguredProvider(this.provider)) {
      return;
    }
    const targetProvider = this.provider;
    const seq = ++this.catalogRequestSeq;
    const refreshSeq = ++this.catalogRefreshSeq;
    this.catalogRefreshing = true;
    this.catalogError = null;
    this.catalogRateLimited = false;

    const body: Record<string, string> = { provider: targetProvider };
    const draftModel = this.getDraftModel(targetProvider);
    if (draftModel) {
      body.model = draftModel;
    }

    try {
      const res = await apiFetch('/api/v1/admin/voice/voices/refresh', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      });
      if (seq !== this.catalogRequestSeq || this.provider !== targetProvider) return;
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
      const data = (await res.json()) as AdminVoiceCatalogResponse;
      if (seq !== this.catalogRequestSeq || this.provider !== targetProvider) return;
      if (data.provider && data.provider !== targetProvider) return;
      this.voiceCatalog = data;
    } catch (err) {
      if (seq !== this.catalogRequestSeq || this.provider !== targetProvider) return;
      this.catalogError =
        err instanceof Error ? err.message : 'Unable to refresh preset voices from provider.';
    } finally {
      if (refreshSeq === this.catalogRefreshSeq) {
        this.catalogRefreshing = false;
      }
    }
  }

  private handleVoiceSearchInput(e: Event): void {
    const target = e.target as { value?: string } | null;
    this.voiceSearchQuery = target?.value ?? '';
  }

  private handleVoiceSearchClear(): void {
    this.voiceSearchQuery = '';
  }

  private handleDraftVoiceChange(e: Event): void {
    const target = e.target as { value?: string } | null;
    const val = target?.value ?? '';
    if (this.provider === 'openai') {
      this.openaiVoice = val;
    } else if (this.provider === 'gemini') {
      this.geminiVoice = val;
    }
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
    const nextProvider = target?.value ?? '';
    if (nextProvider === this.provider) return;
    // Immediately wipe any typed secret so one provider's key can never be submitted to another.
    this.clearApiKeyInput();
    this.pendingReplaceKey = '';
    this.pendingSaveNeedsSecretConfirm = false;
    this.provider = nextProvider;
    this.configError = null;
    this.configSuccess = null;
    this.voiceSearchQuery = '';
    this.syncCatalogForDraftProvider();
  }

  private handleModelInput(e: Event): void {
    const target = e.target as { value?: string } | null;
    const val = target?.value ?? '';
    if (this.provider === 'openai') {
      this.openaiModel = val;
    } else if (this.provider === 'gemini') {
      this.geminiModel = val;
    }
    this.configError = null;
    this.configSuccess = null;
  }

  private handleApiKeyInput(e: Event): void {
    const target = e.target as { value?: string } | null;
    this.draftApiKey = target?.value ?? '';
    this.configError = null;
    this.configSuccess = null;
  }

  private clearApiKeyInput(): void {
    this.draftApiKey = '';
    const input = this.shadowRoot?.querySelector('[data-voice-api-key-input]') as {
      value?: string;
    } | null;
    if (input) {
      input.value = '';
    }
  }

  private focusActionButton(action: string): void {
    const btn = this.shadowRoot?.querySelector(`[data-action="${action}"]`) as HTMLElement | null;
    btn?.focus();
  }

  private async focusConfigErrorAlert(): Promise<void> {
    await this.updateComplete;
    const alert = this.shadowRoot?.querySelector('[data-config-error-alert]') as HTMLElement | null;
    alert?.focus();
  }

  private hasUnsavedDraftChanges(cfg: AdminVoicePayload): boolean {
    return (
      this.provider !== (cfg.provider ?? '') ||
      this.geminiModel.trim() !== (cfg.gemini_model ?? '') ||
      this.geminiVoice.trim() !== (cfg.gemini_voice ?? '') ||
      this.openaiModel.trim() !== (cfg.openai_model ?? '') ||
      this.openaiVoice.trim() !== (cfg.openai_voice ?? '') ||
      this.draftApiKey.trim() !== ''
    );
  }

  private willEvictActiveSessions(cfg: AdminVoicePayload, submittedKey: string): boolean {
    return (
      this.provider !== (cfg.provider ?? '') ||
      this.geminiModel.trim() !== (cfg.gemini_model ?? '') ||
      this.openaiModel.trim() !== (cfg.openai_model ?? '') ||
      submittedKey !== ''
    );
  }

  private handleSaveClick(): void {
    if (!this.voiceConfig || this.configSaving) return;
    const cfg = this.voiceConfig;
    const submittedKey = isConfiguredProvider(this.provider) ? this.draftApiKey.trim() : '';
    // Clear the input buffer and DOM control immediately on submission so the secret never lingers.
    this.clearApiKeyInput();

    const replacingSecret =
      submittedKey !== '' &&
      isConfiguredProvider(this.provider) &&
      this.isProviderSystemSecretConfigured(cfg, this.provider);

    const willEvict = this.willEvictActiveSessions(cfg, submittedKey);
    const activeProviderExists = Boolean(cfg.effective_provider);

    if (replacingSecret || (willEvict && activeProviderExists)) {
      this.pendingReplaceKey = submittedKey;
      this.pendingSaveNeedsSecretConfirm = replacingSecret;
      this.confirmSaveOpen = true;
      return;
    }

    const extra: Record<string, unknown> = {};
    if (submittedKey !== '' && isConfiguredProvider(this.provider)) {
      extra[this.provider === 'openai' ? 'openai_api_key' : 'gemini_api_key'] = submittedKey;
    }

    const successMsg = !willEvict
      ? 'Hub default voice saved. Changes apply at the next voice session; active voice sessions were not disconnected.'
      : submittedKey !== ''
        ? 'Hub Voice provider settings and API key saved and applied live.'
        : 'Hub Voice provider settings saved and applied live.';

    void this.submitConfigPut(extra, successMsg);
  }

  private handleConfirmSave(): void {
    const key = this.pendingReplaceKey;
    const needsSecretConfirm = this.pendingSaveNeedsSecretConfirm;
    this.pendingReplaceKey = '';
    this.pendingSaveNeedsSecretConfirm = false;
    this.confirmSaveOpen = false;

    const extra: Record<string, unknown> = {};
    if (key !== '' && isConfiguredProvider(this.provider)) {
      extra[this.provider === 'openai' ? 'openai_api_key' : 'gemini_api_key'] = key;
    }
    if (needsSecretConfirm) {
      extra.confirm_secret_change = true;
    }

    const successMsg = needsSecretConfirm
      ? `Hub Voice ${isConfiguredProvider(this.provider) ? formatProviderShortName(this.provider) : ''} API key replaced and applied live. Active voice sessions have been closed.`.replace(
          '  ',
          ' '
        )
      : 'Hub Voice provider settings saved and applied live. Active voice sessions have been closed.';

    void this.submitConfigPut(extra, successMsg);
  }

  private handleCancelSave(): void {
    this.pendingReplaceKey = '';
    this.pendingSaveNeedsSecretConfirm = false;
    this.confirmSaveOpen = false;
    this.focusActionButton('save-voice-config');
  }

  private handleConfirmClear(): void {
    this.confirmClearOpen = false;
    if (!isConfiguredProvider(this.provider)) return;
    const targetProvider = this.provider;
    const providerLabel = formatProviderShortName(targetProvider);
    void this.submitConfigPut(
      {
        [targetProvider === 'openai' ? 'clear_openai_api_key' : 'clear_gemini_api_key']: true,
        confirm_secret_change: true,
      },
      `Hub Voice ${providerLabel} system API key cleared. Active voice sessions have been closed.`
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
          openai_model: this.openaiModel.trim(),
          openai_voice: this.openaiVoice.trim(),
          expected_revision: this.voiceConfig.revision,
          ...extra,
        }),
      });
      if (!res.ok) {
        if (res.status === 409) {
          this.conflictNotice = true;
        }
        this.configError = await extractApiError(res, 'Failed to save Hub Voice settings.');
        void this.focusConfigErrorAlert();
        return;
      }
      const data = (await res.json()) as AdminVoicePayload;
      this.applyVoicePayload(data);
      this.syncCatalogForDraftProvider();
      window.dispatchEvent(new CustomEvent(VOICE_PROVIDER_REFRESH_EVENT));
      this.configSuccess = successMsg;
    } catch (err) {
      this.configError = err instanceof Error ? err.message : 'Failed to save Hub Voice settings.';
      void this.focusConfigErrorAlert();
    } finally {
      this.clearApiKeyInput();
      this.pendingReplaceKey = '';
      this.pendingSaveNeedsSecretConfirm = false;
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
        void this.focusConfigErrorAlert();
        return;
      }
      const data = (await res.json()) as AdminVoicePayload;
      this.applyVoicePayload(data);
      this.syncCatalogForDraftProvider();
      window.dispatchEvent(new CustomEvent(VOICE_PROVIDER_REFRESH_EVENT));
      this.configSuccess = 'Hub Voice provider settings reset to defaults.';
    } catch (err) {
      this.configError = err instanceof Error ? err.message : 'Failed to reset Hub Voice settings.';
      void this.focusConfigErrorAlert();
    } finally {
      this.clearApiKeyInput();
      this.pendingReplaceKey = '';
      this.pendingSaveNeedsSecretConfirm = false;
      this.configSaving = false;
    }
  }

  private renderActiveSummaryStrip(cfg: AdminVoicePayload) {
    const activeProvider = cfg.effective_provider || '';
    const isGeminiActive = activeProvider === 'gemini';
    const isOpenAIActive = activeProvider === 'openai';

    const activeModel = isOpenAIActive
      ? cfg.effective_openai_model || cfg.default_openai_model || '—'
      : isGeminiActive
        ? cfg.effective_gemini_model || cfg.default_gemini_model || '—'
        : '—';
    const activeModelSource = isOpenAIActive
      ? cfg.openai_model_source || 'default'
      : isGeminiActive
        ? cfg.gemini_model_source || 'default'
        : '';

    const activeVoice = isOpenAIActive
      ? cfg.effective_openai_voice || 'Provider default'
      : isGeminiActive
        ? cfg.effective_gemini_voice || 'Provider default'
        : '—';
    const activeVoiceSource = isOpenAIActive
      ? cfg.openai_voice_source || 'default'
      : isGeminiActive
        ? cfg.gemini_voice_source || 'default'
        : '';

    const activeCredConfigured = isOpenAIActive
      ? this.isProviderCredentialConfigured(cfg, 'openai')
      : isGeminiActive
        ? this.isProviderCredentialConfigured(cfg, 'gemini')
        : false;
    const activeCredSource = isOpenAIActive
      ? this.formatProviderCredentialSource(cfg, 'openai')
      : isGeminiActive
        ? this.formatProviderCredentialSource(cfg, 'gemini')
        : 'Source: None';

    return html`
      <div class="active-summary-strip" data-active-voice-summary>
        <div class="summary-item">
          <span class="summary-label">Active provider</span>
          <span class="summary-value">${formatProviderDisplayName(activeProvider)}</span>
          <div class="summary-badges">
            <sl-badge variant="neutral">source: ${cfg.provider_source || 'default'}</sl-badge>
          </div>
        </div>

        <div class="summary-item">
          <span class="summary-label">Active model</span>
          <span class="summary-value">${activeModel}</span>
          ${activeModelSource
            ? html`
                <div class="summary-badges">
                  <sl-badge variant="neutral">source: ${activeModelSource}</sl-badge>
                </div>
              `
            : nothing}
        </div>

        <div class="summary-item">
          <span class="summary-label">Active default voice</span>
          <span class="summary-value">${activeVoice}</span>
          ${activeVoiceSource
            ? html`
                <div class="summary-badges">
                  <sl-badge variant="neutral">source: ${activeVoiceSource}</sl-badge>
                </div>
              `
            : nothing}
        </div>

        <div class="summary-item">
          <span class="summary-label">Active credential</span>
          <div class="summary-badges">
            ${isGeminiActive || isOpenAIActive
              ? html`
                  <sl-badge variant=${activeCredConfigured ? 'success' : 'warning'}>
                    ${activeCredConfigured ? 'Configured' : 'Missing'}
                  </sl-badge>
                `
              : html`<span class="summary-value">—</span>`}
            <sl-badge variant="neutral">${activeCredSource}</sl-badge>
          </div>
          <span class="summary-note">Key presence only — not connection-tested</span>
        </div>
      </div>

      ${activeProvider === 'simulator'
        ? html`
            <sl-alert variant="neutral" open data-simulator-env-note>
              Simulator is active via <code>SCION_HUB_VOICE_PROVIDER</code>. Saving a Hub-managed
              provider below overrides the environment setting.
            </sl-alert>
          `
        : nothing}
    `;
  }

  private renderProviderScopedControls(
    cfg: AdminVoicePayload,
    draftProvider: ConfiguredVoiceProvider
  ) {
    const isOpenAI = draftProvider === 'openai';
    const providerLabel = formatProviderShortName(draftProvider);
    const otherProviderLabel = isOpenAI ? 'Gemini' : 'OpenAI';

    const modelLabel = isOpenAI ? 'OpenAI model' : 'Gemini model';
    const modelPlaceholder = isOpenAI
      ? cfg.default_openai_model || 'gpt-realtime-2.1'
      : cfg.default_gemini_model;
    const modelValue = isOpenAI ? this.openaiModel : this.geminiModel;
    const effectiveModel = isOpenAI
      ? cfg.effective_openai_model || modelPlaceholder
      : cfg.effective_gemini_model;
    const modelSource = isOpenAI ? cfg.openai_model_source || 'default' : cfg.gemini_model_source;

    const effectiveEndpoint = isOpenAI
      ? cfg.effective_openai_endpoint ||
        cfg.default_openai_endpoint ||
        'wss://api.openai.com/v1/realtime'
      : cfg.effective_gemini_endpoint;
    const endpointSource = isOpenAI
      ? cfg.openai_endpoint_source || 'default'
      : cfg.gemini_endpoint_source;

    const credConfigured = this.isProviderCredentialConfigured(cfg, draftProvider);
    const sysSecretConfigured = this.isProviderSystemSecretConfigured(cfg, draftProvider);
    const credSource = this.formatProviderCredentialSource(cfg, draftProvider);
    const showMissingKeyWarning = !credConfigured && !this.draftApiKey.trim();

    return html`
      <div class="field-group">
        <sl-input
          data-voice-model-input
          label=${modelLabel}
          placeholder=${modelPlaceholder}
          help-text="Leave blank to use the canonical default model."
          .value=${modelValue}
          @sl-input=${this.handleModelInput}
        ></sl-input>
        <div class="effective-meta">
          <span>Effective: <strong>${effectiveModel}</strong></span>
          <sl-badge variant="neutral">source: ${modelSource}</sl-badge>
        </div>
      </div>

      <div class="field-group">
        <span class="field-label"> Effective ${providerLabel} endpoint (operator-controlled) </span>
        <div class="readonly-box">${effectiveEndpoint}</div>
        <div class="effective-meta">
          <sl-badge variant="neutral">source: ${endpointSource}</sl-badge>
          <span>Custom endpoint overrides are deploy-time operator-only.</span>
        </div>
      </div>

      <div class="field-group" data-provider-credential-section=${draftProvider}>
        <div class="credential-header">
          <sl-badge data-credential-status-badge variant=${credConfigured ? 'success' : 'warning'}>
            ${credConfigured ? 'Configured' : 'Missing'}
          </sl-badge>
          <sl-badge data-credential-source-badge variant="neutral"> ${credSource} </sl-badge>
        </div>

        ${showMissingKeyWarning
          ? html`
              <sl-alert variant="warning" open data-missing-key-warning>
                ${providerLabel} API key is missing. Saving
                ${formatProviderDisplayName(draftProvider)} without a key will fail closed — Voice
                Mode sessions will not fall back to ${otherProviderLabel}.
              </sl-alert>
            `
          : nothing}

        <sl-input
          data-voice-api-key-input
          label="${providerLabel} API key"
          type="password"
          password-toggle
          autocomplete="new-password"
          data-1p-ignore="true"
          data-lpignore="true"
          spellcheck="false"
          placeholder=${sysSecretConfigured
            ? '(configured — leave blank to keep current key)'
            : `Enter ${providerLabel} API key`}
          help-text="Write-only. Stored in Hub internal secret storage (voice.provider.${draftProvider}.api_key) and never returned to clients. Saving does not run a live connection test."
          .value=${this.draftApiKey}
          @sl-input=${this.handleApiKeyInput}
        ></sl-input>

        ${!isOpenAI && cfg.gemini_credential_source === 'hub_secret'
          ? html`
              <p class="legacy-note">
                Currently using legacy Hub secret
                <code>${cfg.effective_gemini_credential_ref}</code>. Saving an API key here switches
                to the dedicated system-managed secret without modifying or deleting the legacy
                shared secret.
              </p>
            `
          : nothing}
      </div>

      ${this.renderDefaultPresetVoiceSubsection(cfg, draftProvider)}
    `;
  }

  private renderDefaultPresetVoiceSubsection(
    cfg: AdminVoicePayload,
    draftProvider: ConfiguredVoiceProvider
  ) {
    const canLoadCatalog = this.shouldLoadCatalogForDraft(cfg, draftProvider);
    const catalog = this.voiceCatalog;
    const isGeminiMissingCredentials =
      draftProvider === 'gemini' &&
      (!cfg.credential_configured ||
        cfg.gemini_credential_source === 'unconfigured' ||
        catalog?.status === 'missing_credentials');
    const allVoices = catalog?.voices ?? [];
    const filteredVoices = this.getFilteredVoices();
    const draftVoice = this.getDraftVoice(draftProvider);
    const effectiveVoice = this.getEffectiveVoice(cfg, draftProvider);
    const voiceSource = this.getVoiceSource(cfg, draftProvider);
    const hasUnavailableSelection =
      Boolean(draftVoice) && !allVoices.some((v) => v.id === draftVoice);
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
                  data-action="refresh-voice-catalog"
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
            <strong>${effectiveVoice || 'Provider default'}</strong>
          </span>
          <sl-badge variant="neutral">source: ${voiceSource}</sl-badge>
        </div>

        ${isGeminiMissingCredentials
          ? html`
              <div class="voice-state-note">
                Configure and save a Gemini API key above to load Gemini preset voices.
              </div>
            `
          : html`
              ${this.catalogLoading && !catalog
                ? html`
                    <div class="catalog-loading" role="status" aria-live="polite">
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
              ${catalogKnown && effectiveVoice && !catalog.hub_voice_compatible
                ? html`
                    <sl-alert variant="warning" open>
                      The saved Hub default voice (${effectiveVoice}) is not compatible with the
                      active provider/model. Sessions will fall back to Provider default until
                      updated.
                    </sl-alert>
                  `
                : nothing}

              <div class="voice-picker-controls">
                <sl-input
                  data-voice-filter-input
                  label="Filter voices"
                  placeholder="Search preset voices..."
                  clearable
                  .value=${this.voiceSearchQuery}
                  @sl-input=${this.handleVoiceSearchInput}
                  @sl-clear=${this.handleVoiceSearchClear}
                ></sl-input>

                <sl-select
                  data-voice-default-select
                  label="Hub default voice"
                  .value=${draftVoice}
                  @sl-change=${this.handleDraftVoiceChange}
                >
                  <sl-option value="">Provider default</sl-option>
                  ${filteredVoices.map(
                    (voice) => html`
                      <sl-option value=${voice.id}>${formatVoiceOptionLabel(voice)}</sl-option>
                    `
                  )}
                  ${hasUnavailableSelection
                    ? html`
                        <sl-option value=${draftVoice}> ${draftVoice} (unavailable) </sl-option>
                      `
                    : nothing}
                </sl-select>
              </div>
            `}

        <p class="voice-notice">Hub default voice changes apply at the next voice session.</p>
      </div>
    `;
  }

  private renderConfirmSaveDialog(cfg: AdminVoicePayload) {
    const replacing = this.pendingSaveNeedsSecretConfirm;
    const targetName = formatProviderDisplayName(this.provider);
    const shortName = isConfiguredProvider(this.provider)
      ? formatProviderShortName(this.provider)
      : '';
    const otherShortName = this.provider === 'openai' ? 'Gemini' : 'OpenAI';
    const providerSwitched = this.provider !== (cfg.provider ?? '');
    const hasEffectiveKey =
      isConfiguredProvider(this.provider) &&
      (this.isProviderCredentialConfigured(cfg, this.provider) || this.pendingReplaceKey !== '');

    const title = replacing
      ? `Replace ${shortName} API key and apply changes?`
      : 'Apply Voice provider changes?';

    let consequenceMessage: string;
    if (!isConfiguredProvider(this.provider)) {
      consequenceMessage =
        'Setting Voice provider to Unconfigured (fail closed) will end active voice sessions immediately. Voice will be unavailable until a provider is configured.';
    } else if (!hasEffectiveKey) {
      const missingKeyArticle = this.provider === 'openai' ? 'an OpenAI' : 'a Gemini';
      consequenceMessage = providerSwitched
        ? `Switching will end active voice sessions. Voice will be unavailable until ${missingKeyArticle} key is configured.`
        : `Updating ${targetName} settings will end active voice sessions. Voice will be unavailable until ${missingKeyArticle} key is configured.`;
    } else {
      const actionVerb = providerSwitched
        ? `Switching to ${targetName}`
        : `Updating ${targetName} settings`;
      consequenceMessage = `${actionVerb} will end active voice sessions immediately. People can reconnect with the microphone.`;
    }

    return html`
      <sl-dialog
        data-confirm-save-dialog
        label=${title}
        ?open=${this.confirmSaveOpen}
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          if (this.confirmSaveOpen) {
            this.handleCancelSave();
          }
        }}
      >
        <p>${consequenceMessage}</p>
        ${replacing
          ? html`
              <p>
                The existing ${shortName} API key will be replaced; ${otherShortName} credentials
                remain untouched.
              </p>
            `
          : nothing}
        <sl-button
          slot="footer"
          variant="default"
          data-action="cancel-save-config"
          @click=${this.handleCancelSave}
        >
          Cancel
        </sl-button>
        <sl-button
          slot="footer"
          variant="primary"
          data-action="confirm-save-config"
          @click=${this.handleConfirmSave}
        >
          ${replacing ? 'Replace key and apply' : 'Save and apply'}
        </sl-button>
      </sl-dialog>
    `;
  }

  private renderConfirmClearDialog() {
    const isOpenAI = this.provider === 'openai';
    const providerLabel = isOpenAI ? 'OpenAI' : 'Gemini';
    const otherProviderLabel = isOpenAI ? 'Gemini' : 'OpenAI';
    const envVarName = isOpenAI ? 'OPENAI_API_KEY' : 'GEMINI_API_KEY';

    return html`
      <sl-dialog
        data-confirm-clear-dialog
        label="Clear ${providerLabel} API key?"
        ?open=${this.confirmClearOpen}
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.confirmClearOpen = false;
          this.focusActionButton('clear-voice-api-key');
        }}
      >
        <p>
          Clearing the system-managed ${providerLabel} API key will immediately close any active
          Voice Mode sessions. ${otherProviderLabel} credentials and saved model/voice settings
          remain intact.
        </p>
        <p>
          New ${providerLabel} sessions will fall back to
          ${isOpenAI
            ? `deployment environment (${envVarName})`
            : `any legacy reference or deployment environment (${envVarName})`},
          or fail closed if none is configured.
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
          Clear ${providerLabel} API key
        </sl-button>
      </sl-dialog>
    `;
  }

  override render() {
    if (this.loading) {
      return html`
        <div class="loading-state" role="status" aria-live="polite">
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
    const draftProvider = isConfiguredProvider(this.provider) ? this.provider : null;
    const canClearSelectedKey = Boolean(
      cfg && draftProvider && this.isProviderSystemSecretConfigured(cfg, draftProvider)
    );
    const hasUnsavedChanges = Boolean(cfg && this.hasUnsavedDraftChanges(cfg));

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
        <div class="section-heading-row">
          <h2>Hub Enablement</h2>
        </div>
        <p class="section-desc">
          Controls the <code>hub.voice_mode</code> experiment gate (shared with Operations Settings
          &rarr; Experiments). When disabled, Voice endpoints remain closed and active sessions are
          terminated immediately.
        </p>

        ${this.experimentError
          ? html`<sl-alert variant="danger" open>${this.experimentError}</sl-alert>`
          : nothing}
        ${this.experimentSuccess
          ? html`
              <sl-alert variant="success" open role="status" aria-live="polite">
                ${this.experimentSuccess}
              </sl-alert>
            `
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
              <div class="section-heading-row">
                <h2>Provider Configuration</h2>
                ${hasUnsavedChanges
                  ? html`
                      <sl-badge variant="primary" data-unsaved-draft-badge>
                        Unsaved changes
                      </sl-badge>
                    `
                  : nothing}
              </div>
              <p class="section-desc">
                Select the Hub Voice provider and optional overrides. Hub-managed settings take
                precedence over deploy-time environment variables and apply live.
              </p>

              ${this.renderActiveSummaryStrip(cfg)}
              ${this.configError
                ? html`
                    <sl-alert variant="danger" open tabindex="-1" data-config-error-alert>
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
                ? html`
                    <sl-alert variant="success" open role="status" aria-live="polite">
                      ${this.configSuccess}
                    </sl-alert>
                  `
                : nothing}

              <div class="field-group">
                <sl-select
                  data-voice-provider-select
                  label="Voice provider"
                  .value=${this.provider}
                  @sl-change=${this.handleProviderChange}
                >
                  <sl-option value="">Unconfigured (fail closed)</sl-option>
                  <sl-option value="gemini">Gemini Live</sl-option>
                  <sl-option value="openai">OpenAI Realtime</sl-option>
                </sl-select>
              </div>

              ${draftProvider
                ? this.renderProviderScopedControls(cfg, draftProvider)
                : html`
                    <div class="voice-state-note" data-fail-closed-notice>
                      Voice Mode fails closed while unconfigured. No provider fallback is used.
                    </div>
                  `}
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
                ${canClearSelectedKey && draftProvider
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
                        Clear ${formatProviderShortName(draftProvider)} API key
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

            ${this.renderReplyRendererSection(cfg)} ${this.renderConfirmSaveDialog(cfg)}
            ${this.renderConfirmClearDialog()}

            <sl-dialog
              data-confirm-reset-dialog
              label="Reset provider settings to defaults?"
              ?open=${this.confirmResetOpen}
              @sl-after-hide=${(e: Event) => {
                if (e.target !== e.currentTarget) return;
                this.confirmResetOpen = false;
                this.focusActionButton('reset-voice-config');
              }}
            >
              <p>
                This resets the Hub Voice provider, Gemini and OpenAI model, and default voice
                settings to defaults and closes active voice sessions. Both stored system-managed
                API keys remain intact (use <strong>Clear API key</strong> to revoke them).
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
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-admin-voice': ScionPageAdminVoice;
  }
}
