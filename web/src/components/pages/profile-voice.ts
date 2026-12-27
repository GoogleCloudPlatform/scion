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
 * Profile -> Microphone / Voice preferences page (`<scion-page-profile-voice>`).
 *
 * Owns per-user Voice activation mode (`push_to_talk`, `toggle_talk`, `hotword`)
 * and bounded hotword phrase list, plus the hands-free turn detection
 * preference (shown only while hub.voice_mode is enabled). Persists via `PATCH /api/v1/users/{id}`.
 * Editing or saving preferences NEVER starts microphone capture or hotword
 * detection.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, state } from 'lit/decorators.js';
import { apiFetch, extractApiError } from '../../client/api.js';
import {
  getVoiceCapabilities,
  getVoicePreferences,
  getVoiceTurnDetection,
  hydrateVoicePreferences,
  setVoicePreferences,
  setVoiceTurnDetection,
  VOICE_CAPABILITIES_CHANGED_EVENT,
  type VoiceActivationMode,
  type VoiceCapabilitiesState,
  type VoiceTurnDetection,
} from '../../client/voice-events.js';
import {
  DEFAULT_HOTWORD_PHRASE,
  resolveHotwordPhraseState,
} from '../../client/voice-hotword-phrases.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  voiceDebugTranscriptEnabled,
  voiceModeEnabled,
} from '../../utils/feature-flags.js';
import type { VoiceMemoryCountDetail } from '../profile/profile-voice-memory.js';
import type {
  EffectiveVoiceSource,
  PresetVoice,
  UserPreferences,
  UserVoiceCatalogResponse,
} from '../../shared/types.js';
import '../profile/profile-voice-confirm.js';
import '../profile/profile-voice-proactive.js';

const VOICE_MAX_HOTWORD_PHRASES = 16;
const VOICE_MAX_HOTWORD_PHRASE_LENGTH = 64;

interface AuthMePayload {
  id?: string;
  preferences?: UserPreferences;
}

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

function formatEffectiveSourceLabel(source: string): string {
  switch (source) {
    case 'user':
      return 'Personal override';
    case 'hub':
      return 'Hub default';
    default:
      return 'Provider default';
  }
}

function formatActiveProviderLabel(provider: string): string {
  switch (provider) {
    case 'gemini':
      return 'Gemini Live';
    case 'openai':
      return 'OpenAI Realtime';
    case 'simulator':
      return 'Simulator';
    default:
      return 'Unconfigured';
  }
}

function isPersistableVoiceProvider(provider: string): provider is 'gemini' | 'openai' {
  return provider === 'gemini' || provider === 'openai';
}

function hasControlChars(value: string): boolean {
  for (let i = 0; i < value.length; i++) {
    const code = value.charCodeAt(i);
    if (code < 0x20 || code === 0x7f || (code >= 0x80 && code <= 0x9f)) {
      return true;
    }
  }
  return false;
}

@customElement('scion-page-profile-voice')
export class ScionPageProfileVoice extends LitElement {
  @state() private loading = true;
  @state() private saving = false;
  @state() private userId: string | null = null;
  @state() private userPreferences: UserPreferences | undefined = undefined;
  @state() private loadError: string | null = null;
  @state() private saveError: string | null = null;
  @state() private saveSuccess = false;

  @state() private mode: VoiceActivationMode = 'push_to_talk';
  @state() private hotwordPhrases: string[] = [];
  @state() private turnDetection: VoiceTurnDetection = 'manual';
  @state() private autoTurnsOffered = voiceModeEnabled();
  @state() private newPhrase = '';
  @state() private phraseError: string | null = null;

  @state() private capabilities: VoiceCapabilitiesState = getVoiceCapabilities();
  @state() private hubVoiceEnabled = voiceModeEnabled();
  @state() private debugTranscriptEnabled = voiceModeEnabled() && voiceDebugTranscriptEnabled();
  @state() private debugTranscriptPrivacyLoaded = false;
  @state() private memoryTabEnabled = voiceModeEnabled();
  @state() private activeTab: 'settings' | 'memory' = 'settings';
  @state() private deepLinkEntryId = '';
  @state() private memoryTabReady = false;
  @state() private memoryCount: number | null = null;
  @state() private memoryLimit = 20;
  private memoryImportPromise: Promise<unknown> | null = null;

  // Preset voice state (from /api/v1/voice/voices when hub.voice_mode is enabled)
  @state() private activeProvider = '';
  @state() private savedVoicePresets: Record<string, string> = {};
  @state() private selectedVoice = '';
  @state() private voiceCatalog: UserVoiceCatalogResponse | null = null;
  @state() private catalogLoading = false;
  @state() private catalogError: string | null = null;
  @state() private voiceSearchQuery = '';
  private catalogRequestSeq = 0;

  private readonly onCapabilitiesChanged = (): void => {
    this.capabilities = getVoiceCapabilities();
  };

  private readonly onFeatureFlagsChanged = (): void => {
    const nextEnabled = voiceModeEnabled();
    const wasEnabled = this.hubVoiceEnabled;
    this.hubVoiceEnabled = nextEnabled;
    this.autoTurnsOffered = nextEnabled;
    this.debugTranscriptEnabled = nextEnabled && voiceDebugTranscriptEnabled();
    if (this.debugTranscriptEnabled) {
      this.ensureDebugTranscriptPrivacyLoaded();
    }
    const nextMemoryEnabled = nextEnabled;
    this.memoryTabEnabled = nextMemoryEnabled;
    if (!nextMemoryEnabled && this.activeTab === 'memory') {
      this.activeTab = 'settings';
    } else if (nextMemoryEnabled) {
      this.syncTabFromLocation();
    }
    if (nextEnabled && !wasEnabled) {
      void this.loadVoiceCatalog();
    } else if (!nextEnabled && wasEnabled) {
      this.catalogRequestSeq++;
      this.catalogLoading = false;
      this.voiceCatalog = null;
      this.catalogError = null;
      this.voiceSearchQuery = '';
    }
  };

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

    .mode-option {
      display: flex;
      flex-direction: column;
      gap: 0.125rem;
      padding: 0.375rem 0;
    }

    .mode-title {
      display: inline-flex;
      align-items: center;
      gap: 0.5rem;
      font-weight: 500;
      color: var(--scion-text);
    }

    .mode-help {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .safari-mic-steps {
      margin: 0.5rem 0 0 0;
      padding-left: 1.25rem;
      font-size: 0.875rem;
      line-height: 1.5;
      color: var(--scion-text);
    }

    .safari-mic-steps li + li {
      margin-top: 0.375rem;
    }

    .safari-mic-note {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0.75rem 0 0 0;
      line-height: 1.5;
    }

    .phrase-form {
      display: flex;
      flex-wrap: wrap;
      align-items: flex-end;
      gap: 0.75rem;
      margin-bottom: 1rem;
    }

    .phrase-form sl-input {
      flex: 1 1 16rem;
    }

    .phrase-list {
      list-style: none;
      margin: 0;
      padding: 0;
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .phrase-item {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      padding: 0.5rem 0.75rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
    }

    .phrase-text {
      font-size: 0.875rem;
      color: var(--scion-text);
      word-break: break-word;
    }

    .empty-phrases {
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      margin: 0;
    }

    .bounds-note {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0.75rem 0 0 0;
    }

    .actions {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      margin-top: 1rem;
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

    .effective-voice-summary {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
      padding: 0.625rem 0.875rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      font-size: 0.875rem;
      color: var(--scion-text);
      margin-bottom: 1rem;
    }

    .voice-picker-controls {
      display: flex;
      flex-direction: column;
      gap: 0.875rem;
      margin-bottom: 0.75rem;
    }

    .voice-note {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0.75rem 0 0 0;
    }

    .catalog-loading {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      padding: 0.5rem 0;
    }

    .voice-tablist {
      display: flex;
      flex-wrap: wrap;
      gap: 0.5rem;
      margin-bottom: 1.25rem;
      border-bottom: 1px solid var(--scion-border);
      padding-bottom: 0.5rem;
    }

    .voice-tab {
      display: inline-flex;
      align-items: center;
      min-height: 44px;
      padding: 0.5rem 1rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
      color: var(--scion-text-muted);
      font-size: 0.875rem;
      font-weight: 600;
      font-family: inherit;
      cursor: pointer;
    }

    .voice-tab[aria-selected='true'] {
      border-color: var(--scion-primary);
      background: var(--scion-primary-tint);
      color: var(--scion-text);
    }

    .voice-tab:focus-visible {
      outline: 2px solid var(--scion-primary);
      outline-offset: 2px;
    }
  `;

  private ensureDebugTranscriptPrivacyLoaded(): void {
    if (this.debugTranscriptPrivacyLoaded) return;
    void import('../voice/voice-debug-transcript-privacy.js').then(() => {
      this.debugTranscriptPrivacyLoaded = true;
    });
  }

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener(VOICE_CAPABILITIES_CHANGED_EVENT, this.onCapabilitiesChanged);
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.onFeatureFlagsChanged);
    if (this.debugTranscriptEnabled) {
      this.ensureDebugTranscriptPrivacyLoaded();
    }
    this.syncTabFromLocation();
    void this.loadPreferences();
  }

  private syncTabFromLocation(): void {
    if (!this.memoryTabEnabled || typeof window === 'undefined') return;
    const params = new URLSearchParams(window.location.search);
    const tabParam = params.get('tab');
    const entryParam = params.get('entry')?.trim() ?? '';
    const hash = window.location.hash.replace(/^#/, '').toLowerCase();
    if (tabParam === 'memory' || hash === 'memory') {
      this.activeTab = 'memory';
      this.deepLinkEntryId = entryParam;
      void this.ensureMemoryTabLoaded();
    }
  }

  private async ensureMemoryTabLoaded(): Promise<void> {
    if (this.memoryTabReady) return;
    if (!this.memoryImportPromise) {
      this.memoryImportPromise = import('../profile/profile-voice-memory.js');
    }
    try {
      await this.memoryImportPromise;
      this.memoryTabReady = true;
    } catch {
      this.memoryImportPromise = null;
    }
  }

  private selectTab(tab: 'settings' | 'memory'): void {
    this.activeTab = tab;
    if (tab === 'memory') {
      void this.ensureMemoryTabLoaded();
    }
  }

  private handleTabKeyDown(e: KeyboardEvent): void {
    if (e.key !== 'ArrowRight' && e.key !== 'ArrowLeft' && e.key !== 'Home' && e.key !== 'End') {
      return;
    }
    e.preventDefault();
    const nextTab: 'settings' | 'memory' =
      e.key === 'Home'
        ? 'settings'
        : e.key === 'End'
          ? 'memory'
          : this.activeTab === 'settings'
            ? 'memory'
            : 'settings';
    this.selectTab(nextTab);
    void this.updateComplete.then(() => {
      const btn = this.renderRoot.querySelector<HTMLButtonElement>(`#voice-tab-${nextTab}`);
      btn?.focus();
    });
  }

  private readonly handleMemoryCountChanged = (e: CustomEvent<VoiceMemoryCountDetail>): void => {
    this.memoryCount = e.detail.count;
    this.memoryLimit = e.detail.limit || 20;
  };

  override disconnectedCallback(): void {
    window.removeEventListener(VOICE_CAPABILITIES_CHANGED_EVENT, this.onCapabilitiesChanged);
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.onFeatureFlagsChanged);
    super.disconnectedCallback();
  }

  private async loadPreferences(): Promise<void> {
    this.loading = true;
    this.loadError = null;
    try {
      const mePromise = apiFetch('/auth/me');
      const catalogPromise = this.hubVoiceEnabled ? this.fetchVoiceCatalog() : Promise.resolve();
      const [res] = await Promise.all([mePromise, catalogPromise]);

      if (!res.ok) {
        this.loadError = await extractApiError(res, 'Failed to load profile voice preferences.');
        return;
      }
      const data = (await res.json()) as AuthMePayload;
      this.userId = data.id ?? null;
      this.userPreferences = data.preferences;
      hydrateVoicePreferences(data.preferences);
      const current = getVoicePreferences();
      this.mode = current.mode;
      this.hotwordPhrases = [...current.hotwordPhrases];
      this.turnDetection = getVoiceTurnDetection();
      this.savedVoicePresets = { ...(data.preferences?.voicePresets ?? {}) };
      if (!this.voiceCatalog && this.activeProvider) {
        this.selectedVoice = this.savedVoicePresets[this.activeProvider] ?? '';
      }
    } catch (err) {
      this.loadError = err instanceof Error ? err.message : 'Failed to load profile preferences.';
    } finally {
      this.loading = false;
    }
  }

  private async fetchVoiceCatalog(): Promise<void> {
    const seq = ++this.catalogRequestSeq;
    this.catalogLoading = true;
    this.catalogError = null;
    try {
      const res = await apiFetch('/api/v1/voice/voices');
      if (seq !== this.catalogRequestSeq) return;
      if (!res.ok) {
        this.catalogError = await extractApiError(
          res,
          'Preset voice options are currently unavailable.'
        );
        return;
      }
      const data = (await res.json()) as UserVoiceCatalogResponse;
      if (seq !== this.catalogRequestSeq) return;
      this.voiceCatalog = data;
      this.activeProvider = data.provider ?? '';
      this.selectedVoice =
        data.user_voice ??
        (this.activeProvider ? (this.savedVoicePresets[this.activeProvider] ?? '') : '');
    } catch (err) {
      if (seq !== this.catalogRequestSeq) return;
      this.catalogError =
        err instanceof Error ? err.message : 'Preset voice options are currently unavailable.';
    } finally {
      if (seq === this.catalogRequestSeq) {
        this.catalogLoading = false;
      }
    }
  }

  private async loadVoiceCatalog(): Promise<void> {
    if (!this.hubVoiceEnabled) return;
    await this.fetchVoiceCatalog();
  }

  private handleVoiceSearchInput(e: Event): void {
    const target = e.target as { value?: string } | null;
    this.voiceSearchQuery = target?.value ?? '';
  }

  private handleVoiceSearchClear(): void {
    this.voiceSearchQuery = '';
  }

  private handleSelectedVoiceChange(e: Event): void {
    const target = e.target as { value?: string } | null;
    this.selectedVoice = target?.value ?? '';
    this.saveSuccess = false;
    this.saveError = null;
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

  private updateLocalCatalogAfterSave(): void {
    if (!this.voiceCatalog || !this.activeProvider) return;
    const cat = this.voiceCatalog;
    const voices = cat.voices ?? [];
    const catalogKnown = cat.status === 'ready' || cat.status === 'stale_cached';
    const userVoice = this.selectedVoice;
    const hubVoice = cat.hub_default_voice ?? '';

    const userInCatalog = voices.some((v) => v.id === userVoice);
    const hubInCatalog = voices.some((v) => v.id === hubVoice);

    let effectiveVoice = '';
    let effectiveSource: EffectiveVoiceSource = 'provider_default';
    let userVoiceCompatible = true;

    if (!catalogKnown) {
      if (userVoice) {
        effectiveVoice = userVoice;
        effectiveSource = 'user';
      } else if (hubVoice) {
        effectiveVoice = hubVoice;
        effectiveSource = 'hub';
      }
    } else {
      const userOK = Boolean(userVoice) && userInCatalog;
      const hubOK = Boolean(hubVoice) && hubInCatalog;
      userVoiceCompatible = !userVoice || userOK;
      if (userOK) {
        effectiveVoice = userVoice;
        effectiveSource = 'user';
      } else if (hubOK) {
        effectiveVoice = hubVoice;
        effectiveSource = 'hub';
      }
    }

    this.voiceCatalog = {
      ...cat,
      user_voice: userVoice,
      effective_voice: effectiveVoice,
      effective_source: effectiveSource,
      user_voice_compatible: userVoiceCompatible,
      unavailable_reason: userVoiceCompatible ? '' : cat.unavailable_reason,
    };
  }

  private handleModeChange(e: Event): void {
    const target = e.target as { value?: string } | null;
    const val = target?.value;
    if (val === 'push_to_talk' || val === 'toggle_talk' || val === 'hotword') {
      this.mode = val;
      this.saveSuccess = false;
      this.saveError = null;
    }
  }

  private handleTurnDetectionChange(e: Event): void {
    const target = e.target as { checked?: boolean } | null;
    this.turnDetection = target?.checked ? 'auto' : 'manual';
    this.saveSuccess = false;
    this.saveError = null;
  }

  private handleNewPhraseInput(e: Event): void {
    const target = e.target as { value?: string } | null;
    this.newPhrase = target?.value ?? '';
    this.phraseError = null;
  }

  private handlePhraseKeyDown(e: KeyboardEvent): void {
    if (e.key === 'Enter') {
      e.preventDefault();
      this.handleAddPhrase();
    }
  }

  private handleAddPhrase(): void {
    this.phraseError = null;
    this.saveSuccess = false;
    const trimmed = this.newPhrase.trim();
    if (!trimmed) {
      this.phraseError = 'Enter a non-empty hotword phrase.';
      return;
    }
    if (hasControlChars(trimmed)) {
      this.phraseError = 'Hotword phrases cannot contain control characters.';
      return;
    }
    if ([...trimmed].length > VOICE_MAX_HOTWORD_PHRASE_LENGTH) {
      this.phraseError = `Each phrase must be at most ${VOICE_MAX_HOTWORD_PHRASE_LENGTH} characters.`;
      return;
    }
    if (this.hotwordPhrases.length >= VOICE_MAX_HOTWORD_PHRASES) {
      this.phraseError = `You can save at most ${VOICE_MAX_HOTWORD_PHRASES} hotword phrases.`;
      return;
    }
    const lower = trimmed.toLowerCase();
    if (this.hotwordPhrases.some((p) => p.toLowerCase() === lower)) {
      this.phraseError = `Phrase "${trimmed}" is already in your list.`;
      return;
    }
    this.hotwordPhrases = [...this.hotwordPhrases, trimmed];
    this.newPhrase = '';
  }

  private handleRemovePhrase(index: number): void {
    this.hotwordPhrases = this.hotwordPhrases.filter((_, i) => i !== index);
    this.phraseError = null;
    this.saveSuccess = false;
  }

  private async handleSave(): Promise<void> {
    if (!this.userId || this.saving) return;
    this.saving = true;
    this.saveError = null;
    this.saveSuccess = false;
    try {
      const preferencesPayload: Record<string, unknown> = {
        voiceMode: this.mode,
        voiceHotwordPhrases: this.hotwordPhrases,
      };
      // Only write the preference while the experiment is offered so a client
      // without it never overwrites a value saved elsewhere.
      if (this.autoTurnsOffered) {
        preferencesPayload.voiceTurnDetection = this.turnDetection;
      }
      if (this.hubVoiceEnabled && isPersistableVoiceProvider(this.activeProvider)) {
        preferencesPayload.voicePresets = {
          [this.activeProvider]: this.selectedVoice,
        };
      }
      const res = await apiFetch(`/api/v1/users/${encodeURIComponent(this.userId)}`, {
        method: 'PATCH',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          preferences: preferencesPayload,
        }),
      });
      if (!res.ok) {
        this.saveError = await extractApiError(res, 'Failed to save voice preferences.');
        return;
      }
      setVoicePreferences({
        mode: this.mode,
        hotwordPhrases: this.hotwordPhrases,
      });
      if (this.autoTurnsOffered) {
        setVoiceTurnDetection(this.turnDetection);
      }
      if (this.hubVoiceEnabled && isPersistableVoiceProvider(this.activeProvider)) {
        if (this.selectedVoice) {
          this.savedVoicePresets = {
            ...this.savedVoicePresets,
            [this.activeProvider]: this.selectedVoice,
          };
        } else {
          const nextPresets = { ...this.savedVoicePresets };
          delete nextPresets[this.activeProvider];
          this.savedVoicePresets = nextPresets;
        }
        this.updateLocalCatalogAfterSave();
      }
      this.saveSuccess = true;
    } catch (err) {
      this.saveError = err instanceof Error ? err.message : 'Failed to save voice preferences.';
    } finally {
      this.saving = false;
    }
  }

  override render() {
    if (this.loading) {
      return html`
        <div class="loading-state">
          <sl-spinner></sl-spinner>
          <span>Loading microphone and voice preferences...</span>
        </div>
      `;
    }

    return html`
      <div class="page-header">
        <h1>Microphone / Voice</h1>
        <p>
          Choose how you activate Voice Mode and manage your personal hotword phrase list. Saving
          preferences never opens your microphone.
        </p>
      </div>

      ${this.memoryTabEnabled
        ? html`
            <div
              class="voice-tablist"
              role="tablist"
              aria-label="Voice profile sections"
              @keydown=${this.handleTabKeyDown}
            >
              <button
                type="button"
                role="tab"
                id="voice-tab-settings"
                class="voice-tab"
                aria-selected=${this.activeTab === 'settings' ? 'true' : 'false'}
                aria-controls="voice-panel-settings"
                tabindex=${this.activeTab === 'settings' ? '0' : '-1'}
                @click=${(): void => this.selectTab('settings')}
              >
                Voice settings
              </button>
              <button
                type="button"
                role="tab"
                id="voice-tab-memory"
                class="voice-tab"
                aria-selected=${this.activeTab === 'memory' ? 'true' : 'false'}
                aria-controls="voice-panel-memory"
                tabindex=${this.activeTab === 'memory' ? '0' : '-1'}
                @click=${(): void => this.selectTab('memory')}
              >
                ${this.memoryCount !== null
                  ? `Memory (${this.memoryCount} / ${this.memoryLimit})`
                  : 'Memory'}
              </button>
            </div>
          `
        : nothing}
      ${this.memoryTabEnabled && this.activeTab === 'memory'
        ? html`
            <div role="tabpanel" id="voice-panel-memory" aria-labelledby="voice-tab-memory">
              ${this.memoryTabReady
                ? html`
                    <scion-profile-voice-memory
                      .focusedEntryId=${this.deepLinkEntryId}
                      @voice-memory-count-changed=${this.handleMemoryCountChanged}
                    ></scion-profile-voice-memory>
                  `
                : html`
                    <div class="loading-state" role="status">
                      <sl-spinner></sl-spinner>
                      <span>Loading personal memory…</span>
                    </div>
                  `}
            </div>
          `
        : html`
            <div
              role=${this.memoryTabEnabled ? 'tabpanel' : nothing}
              id=${this.memoryTabEnabled ? 'voice-panel-settings' : nothing}
              aria-labelledby=${this.memoryTabEnabled ? 'voice-tab-settings' : nothing}
            >
              ${this.loadError
                ? html`<sl-alert variant="danger" open>${this.loadError}</sl-alert>`
                : nothing}
              ${!this.hubVoiceEnabled
                ? html`
                    <sl-alert variant="neutral" open>
                      Voice Mode is currently disabled on this Hub. Your preferences are saved and
                      preserved here, and remain inactive while Hub Voice Mode is off.
                    </sl-alert>
                  `
                : nothing}
              ${this.saveError
                ? html`<sl-alert variant="danger" open>${this.saveError}</sl-alert>`
                : nothing}
              ${this.saveSuccess
                ? html`<sl-alert variant="success" open>Voice preferences saved.</sl-alert>`
                : nothing}

              <div class="section-card">
                <h2>Activation Mode</h2>
                <p class="section-desc">
                  Select how you prefer to trigger voice requests. Press-to-talk is the default when
                  no preference is set.
                </p>

                <sl-radio-group
                  label="Voice activation mode"
                  .value=${this.mode}
                  @sl-change=${this.handleModeChange}
                >
                  <sl-radio value="push_to_talk">
                    <div class="mode-option">
                      <span class="mode-title">Press-to-talk</span>
                      <span class="mode-help">
                        Hold the microphone control while speaking and release to send.
                      </span>
                    </div>
                  </sl-radio>

                  <sl-radio value="toggle_talk">
                    <div class="mode-option">
                      <span class="mode-title">
                        Press-to-toggle
                        ${!this.capabilities.toggleTalkAvailable
                          ? html`<sl-badge variant="neutral">Unavailable</sl-badge>`
                          : nothing}
                      </span>
                      <span class="mode-help">
                        Press once to start capturing and press again to stop and send.
                        ${!this.capabilities.toggleTalkAvailable
                          ? 'Currently unavailable in this client; your saved choice is preserved.'
                          : ''}
                      </span>
                    </div>
                  </sl-radio>

                  <sl-radio value="hotword">
                    <div class="mode-option">
                      <span class="mode-title">
                        Hotword
                        ${!this.capabilities.hotwordAvailable
                          ? html`<sl-badge variant="neutral">Unavailable</sl-badge>`
                          : nothing}
                      </span>
                      <span class="mode-help">
                        Listen locally for one of your hotword phrases before sending audio.
                        ${!this.capabilities.hotwordAvailable
                          ? 'Local hotword detection is not yet available; your selection and phrase list are preserved without activating the microphone.'
                          : ''}
                      </span>
                    </div>
                  </sl-radio>
                </sl-radio-group>
              </div>

              <scion-profile-voice-confirm
                .liveEnabled=${this.hubVoiceEnabled}
                .userId=${this.userId}
                .preferences=${this.userPreferences}
              ></scion-profile-voice-confirm>

              <div class="section-card" id="safari-mic-help">
                <h2>Browser microphone permission</h2>
                <p class="section-desc">
                  Voice asks for microphone access when you activate the mic. In hands-free mode it
                  stays on between turns. Turn the mic off to stop listening. Connecting or changing
                  preferences won’t turn it on.
                </p>
                <sl-details summary="Safari or Chrome keeps asking for the microphone?">
                  <p class="section-desc">
                    Set Microphone to <strong>Allow</strong> for this site so your browser may stop
                    asking each time.
                  </p>
                  <ol class="safari-mic-steps">
                    <li>
                      <strong>Safari on Mac:</strong> With this site open, choose Safari &gt;
                      Settings for This Website, then set Microphone to Allow. You can also open
                      Safari &gt; Settings &gt; Websites &gt; Microphone and set this site to Allow.
                    </li>
                    <li>
                      <strong>Chrome on iPhone:</strong> Open the iPhone Settings app, choose
                      Chrome, then turn Microphone on. Reload this page afterward.
                    </li>
                    <li>
                      <strong>Safari on iPhone or iPad:</strong> Tap the aA (or page settings)
                      button in the address bar, choose Website Settings, then set Microphone to
                      Allow.
                    </li>
                  </ol>
                  <p class="safari-mic-note">
                    If you chose Don&rsquo;t Allow earlier, change the setting to Allow and reload
                    this page. Turn the mic off in Voice to stop listening.
                  </p>
                </sl-details>
              </div>

              ${this.autoTurnsOffered
                ? html`
                    <div class="section-card">
                      <h2>Hands-free turn detection</h2>
                      <p class="section-desc">
                        Experimental. With Press-to-toggle, keep the microphone open and let Voice
                        Mode end each message after a natural pause. Use the Finish button to send
                        and stop, or Cancel to discard and stop. Headphones are recommended. Off by
                        default.
                      </p>
                      <sl-switch
                        id="turn-detection-auto"
                        .checked=${this.turnDetection === 'auto'}
                        @sl-change=${this.handleTurnDetectionChange}
                      >
                        End my turn automatically when I pause
                      </sl-switch>
                    </div>
                  `
                : nothing}

              <div class="section-card">
                <h2>Hotword Phrases</h2>
                <p class="section-desc">
                  Manage your personal hotword phrases. Your phrase list is preserved even when you
                  switch activation modes.
                </p>

                <div class="phrase-form">
                  <sl-input
                    label="Add hotword phrase"
                    placeholder="e.g. Hey Scion"
                    .value=${this.newPhrase}
                    @sl-input=${this.handleNewPhraseInput}
                    @keydown=${this.handlePhraseKeyDown}
                  ></sl-input>
                  <sl-button variant="default" @click=${this.handleAddPhrase}>
                    <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                    Add phrase
                  </sl-button>
                </div>

                ${this.phraseError
                  ? html`<sl-alert variant="warning" open>${this.phraseError}</sl-alert>`
                  : nothing}
                ${this.hotwordPhrases.length === 0
                  ? html`<p class="empty-phrases" data-hotword-default-note>
                      No custom hotword phrases saved. Default active phrase:
                      <strong>${DEFAULT_HOTWORD_PHRASE}</strong>.
                    </p>`
                  : (() => {
                      const phraseState = resolveHotwordPhraseState(this.hotwordPhrases);
                      return html`
                        ${!phraseState.supported
                          ? html`<p class="bounds-note" data-hotword-custom-unavailable>
                              Saved phrase '${phraseState.activePhrase}' is unavailable in this lab.
                              Hotword stays disarmed; use manual activation or put
                              '${DEFAULT_HOTWORD_PHRASE}' first.
                            </p>`
                          : nothing}
                        <ul class="phrase-list">
                          ${this.hotwordPhrases.map((phrase, idx) => {
                            const badge =
                              idx === 0
                                ? phraseState.supported
                                  ? html`<sl-badge variant="success" data-phrase-status="active"
                                      >Active</sl-badge
                                    >`
                                  : html`<sl-badge
                                      variant="warning"
                                      data-phrase-status="unavailable"
                                      >Saved · Unavailable</sl-badge
                                    >`
                                : html`<sl-badge variant="neutral" data-phrase-status="inactive"
                                    >Inactive</sl-badge
                                  >`;
                            return html`
                              <li class="phrase-item">
                                <span class="phrase-text">${phrase}</span>
                                ${badge}
                                <sl-button
                                  size="small"
                                  variant="text"
                                  @click=${() => this.handleRemovePhrase(idx)}
                                >
                                  Remove
                                </sl-button>
                              </li>
                            `;
                          })}
                        </ul>
                      `;
                    })()}

                <p class="bounds-note">
                  Up to ${VOICE_MAX_HOTWORD_PHRASES} phrases, max ${VOICE_MAX_HOTWORD_PHRASE_LENGTH}
                  characters each. Leading and trailing whitespace is trimmed; empty, duplicate, and
                  control characters are rejected.
                </p>
              </div>

              ${this.renderPresetVoiceSection()}
              ${this.debugTranscriptEnabled && this.debugTranscriptPrivacyLoaded
                ? html`<scion-voice-debug-transcript-privacy></scion-voice-debug-transcript-privacy>`
                : nothing}

              <div class="actions">
                <sl-button
                  variant="primary"
                  ?loading=${this.saving}
                  ?disabled=${this.saving || !this.userId}
                  @click=${this.handleSave}
                >
                  Save preferences
                </sl-button>
              </div>

              ${this.hubVoiceEnabled
                ? html`<scion-profile-voice-proactive></scion-profile-voice-proactive>`
                : nothing}
            </div>
          `}
    `;
  }

  private renderPresetVoiceSection() {
    if (!this.hubVoiceEnabled) {
      return html`
        <div class="section-card" data-section="preset-voice">
          <h2>Preset Voice</h2>
          <p class="section-desc">
            Preset voice selection is available when Hub Voice Mode is enabled. Any saved voice
            selections remain preserved.
          </p>
        </div>
      `;
    }

    const catalog = this.voiceCatalog;
    const allVoices = catalog?.voices ?? [];
    const filteredVoices = this.getFilteredVoices();
    const effectiveVoiceId = catalog?.effective_voice ?? '';
    const effectiveMatch = allVoices.find((v) => v.id === effectiveVoiceId);
    const effectiveVoiceName = effectiveVoiceId
      ? effectiveMatch?.display_name || effectiveVoiceId
      : 'Provider default';
    const effectiveSourceLabel = formatEffectiveSourceLabel(
      catalog?.effective_source ?? 'provider_default'
    );
    const fallbackLabel =
      catalog?.effective_source === 'hub' && catalog.hub_default_voice
        ? `Hub default (${catalog.hub_default_voice})`
        : 'Provider default';
    const isIncompatible = Boolean(catalog?.user_voice) && catalog?.user_voice_compatible === false;
    const isUnavailableCatalog = catalog?.status === 'unavailable' || Boolean(this.catalogError);
    const isStaleCatalog = catalog?.status === 'stale_cached' || Boolean(catalog?.stale);
    const hasUnavailableSelection =
      Boolean(this.selectedVoice) && !allVoices.some((v) => v.id === this.selectedVoice);

    return html`
      <div class="section-card" data-section="preset-voice">
        <h2>Preset Voice</h2>
        <p class="section-desc">
          Optionally choose a personal preset voice for Voice Mode replies, or use the Hub default.
        </p>

        ${this.catalogLoading && !catalog
          ? html`
              <div class="catalog-loading">
                <sl-spinner></sl-spinner>
                <span>Loading preset voices...</span>
              </div>
            `
          : html`
              ${catalog
                ? html`
                    <div class="effective-voice-summary" data-effective-voice-summary>
                      <span>
                        Active provider:
                        <strong>${formatActiveProviderLabel(catalog.provider)}</strong>
                      </span>
                      <span aria-hidden="true">·</span>
                      <span>
                        Effective voice:
                        <strong>${effectiveVoiceName}</strong>
                        (${effectiveSourceLabel})
                      </span>
                    </div>
                  `
                : nothing}
              ${isIncompatible
                ? html`
                    <sl-alert variant="warning" open>
                      ${catalog?.unavailable_reason ||
                      `Your saved voice (${catalog?.user_voice}) is unavailable for the active provider or model. Your saved choice is preserved until it becomes available again or you change it; currently using ${fallbackLabel}.`}
                    </sl-alert>
                  `
                : nothing}
              ${isUnavailableCatalog
                ? html`
                    <sl-alert variant="neutral" open>
                      Preset voice options are currently unavailable. You can keep "Use Hub default"
                      or try again later.
                    </sl-alert>
                  `
                : isStaleCatalog
                  ? html`
                      <sl-alert variant="neutral" open>
                        Showing cached preset voices while voice discovery is temporarily
                        unavailable.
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
                  label="Preferred preset voice"
                  .value=${this.selectedVoice}
                  @sl-change=${this.handleSelectedVoiceChange}
                >
                  <sl-option value="">Use Hub default</sl-option>
                  ${filteredVoices.map(
                    (voice) => html`
                      <sl-option value=${voice.id}>${formatVoiceOptionLabel(voice)}</sl-option>
                    `
                  )}
                  ${hasUnavailableSelection
                    ? html`
                        <sl-option value=${this.selectedVoice}>
                          ${this.selectedVoice} (unavailable)
                        </sl-option>
                      `
                    : nothing}
                </sl-select>
              </div>

              <p class="voice-note">
                Voice changes apply at your next voice session for both immediate and delayed
                replies.
              </p>
            `}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-profile-voice': ScionPageProfileVoice;
  }
}
