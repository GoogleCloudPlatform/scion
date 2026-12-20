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
 * and bounded hotword phrase list. Persists via `PATCH /api/v1/users/{id}`.
 * Editing or saving preferences NEVER starts microphone capture or hotword
 * detection.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, state } from 'lit/decorators.js';
import { apiFetch, extractApiError } from '../../client/api.js';
import {
  getVoiceCapabilities,
  getVoicePreferences,
  hydrateVoicePreferences,
  setVoicePreferences,
  VOICE_CAPABILITIES_CHANGED_EVENT,
  type VoiceActivationMode,
  type VoiceCapabilitiesState,
} from '../../client/voice-events.js';
import { FEATURE_FLAGS_CHANGED_EVENT, voiceModeEnabled } from '../../utils/feature-flags.js';
import type { UserPreferences } from '../../shared/types.js';

const VOICE_MAX_HOTWORD_PHRASES = 16;
const VOICE_MAX_HOTWORD_PHRASE_LENGTH = 64;

interface AuthMePayload {
  id?: string;
  preferences?: UserPreferences;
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
  @state() private loadError: string | null = null;
  @state() private saveError: string | null = null;
  @state() private saveSuccess = false;

  @state() private mode: VoiceActivationMode = 'push_to_talk';
  @state() private hotwordPhrases: string[] = [];
  @state() private newPhrase = '';
  @state() private phraseError: string | null = null;

  @state() private capabilities: VoiceCapabilitiesState = getVoiceCapabilities();
  @state() private hubVoiceEnabled = voiceModeEnabled();

  private readonly onCapabilitiesChanged = (): void => {
    this.capabilities = getVoiceCapabilities();
  };

  private readonly onFeatureFlagsChanged = (): void => {
    this.hubVoiceEnabled = voiceModeEnabled();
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
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener(VOICE_CAPABILITIES_CHANGED_EVENT, this.onCapabilitiesChanged);
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.onFeatureFlagsChanged);
    void this.loadPreferences();
  }

  override disconnectedCallback(): void {
    window.removeEventListener(VOICE_CAPABILITIES_CHANGED_EVENT, this.onCapabilitiesChanged);
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.onFeatureFlagsChanged);
    super.disconnectedCallback();
  }

  private async loadPreferences(): Promise<void> {
    this.loading = true;
    this.loadError = null;
    try {
      const res = await apiFetch('/auth/me');
      if (!res.ok) {
        this.loadError = await extractApiError(res, 'Failed to load profile voice preferences.');
        return;
      }
      const data = (await res.json()) as AuthMePayload;
      this.userId = data.id ?? null;
      hydrateVoicePreferences(data.preferences);
      const current = getVoicePreferences();
      this.mode = current.mode;
      this.hotwordPhrases = [...current.hotwordPhrases];
    } catch (err) {
      this.loadError = err instanceof Error ? err.message : 'Failed to load profile preferences.';
    } finally {
      this.loading = false;
    }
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
      const res = await apiFetch(`/api/v1/users/${encodeURIComponent(this.userId)}`, {
        method: 'PATCH',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          preferences: {
            voiceMode: this.mode,
            voiceHotwordPhrases: this.hotwordPhrases,
          },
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

      ${this.loadError
        ? html`<sl-alert variant="danger" open>${this.loadError}</sl-alert>`
        : nothing}
      ${!this.hubVoiceEnabled
        ? html`
            <sl-alert variant="neutral" open>
              Voice Mode is currently disabled on this Hub. Your preferences are saved and preserved
              here, and remain inactive while Hub Voice Mode is off.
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
          Select how you prefer to trigger voice requests. Press-to-talk is the default when no
          preference is set.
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

      <div class="section-card">
        <h2>Hotword Phrases</h2>
        <p class="section-desc">
          Manage your personal hotword phrases. Your phrase list is preserved even when you switch
          activation modes.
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
          ? html`<p class="empty-phrases">No hotword phrases saved yet.</p>`
          : html`
              <ul class="phrase-list">
                ${this.hotwordPhrases.map(
                  (phrase, idx) => html`
                    <li class="phrase-item">
                      <span class="phrase-text">${phrase}</span>
                      <sl-button
                        size="small"
                        variant="text"
                        @click=${() => this.handleRemovePhrase(idx)}
                      >
                        Remove
                      </sl-button>
                    </li>
                  `
                )}
              </ul>
            `}

        <p class="bounds-note">
          Up to ${VOICE_MAX_HOTWORD_PHRASES} phrases, max ${VOICE_MAX_HOTWORD_PHRASE_LENGTH}
          characters each. Leading and trailing whitespace is trimmed; empty, duplicate, and control
          characters are rejected.
        </p>
      </div>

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
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-profile-voice': ScionPageProfileVoice;
  }
}
