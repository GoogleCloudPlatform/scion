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
 * Profile -> Voice -> Confirm before sending (`<scion-profile-voice-confirm>`,
 * ptone/scion#12763).
 *
 * Nullable explicit on/off preference, default on. Opting out needs one
 * explicit warning and acknowledgment here (never per request). Every write
 * carries the expected preference revision and is shown as saved only after
 * the Hub acknowledges it and the value is read back. The preference is
 * user-only: nothing is kept in browser storage and no message content is
 * handled.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { apiFetch } from '../../client/api.js';
import type { UserPreferences, UserVoiceCatalogResponse } from '../../shared/types.js';
import {
  buildConfirmPatch,
  normalizeHubPolicy,
  normalizeSavedConfirmPref,
  resolveEffectiveConfirm,
  VOICE_CONFIRM_HUB_REQUIRED_COPY,
  VOICE_CONFIRM_NEARBY_DISCLOSURE,
  VOICE_CONFIRM_OPT_OUT_WARNING,
  VOICE_CONFIRM_UNVERIFIED_COPY,
  type HubConfirmPolicy,
  type SavedConfirmPref,
} from '../../client/voice-confirm-pref.js';

/**
 * How long a verified Hub policy answer may back an "effective off" display.
 * After this the indication is cleared and the policy is re-read, so a stale
 * answer never persists while the tab stays open and visible.
 */
export const POLICY_FRESH_MS = 60_000;

interface AuthMePayload {
  id?: string;
  preferences?: UserPreferences;
}

async function errorReason(res: Response): Promise<{ message: string; reason: string }> {
  try {
    const body = (await res.json()) as {
      error?: { message?: unknown; details?: { reason?: unknown } };
    };
    return {
      message: typeof body.error?.message === 'string' ? body.error.message : '',
      reason: typeof body.error?.details?.reason === 'string' ? body.error.details.reason : '',
    };
  } catch {
    return { message: '', reason: '' };
  }
}

@customElement('scion-profile-voice-confirm')
export class ScionProfileVoiceConfirm extends LitElement {
  /** False while hub.voice_mode is disabled: the control is read-only and nothing is written. */
  @property({ type: Boolean }) liveEnabled = true;
  /** Signed-in user id, from the page's single `/auth/me` read. */
  @property({ attribute: false }) userId: string | null = null;
  /** The user's stored preferences from that read. */
  @property({ attribute: false }) preferences: UserPreferences | undefined = undefined;

  @state() private loading = true;
  @state() private loadError: string | null = null;
  @state() private saved: SavedConfirmPref = null;
  @state() private revision = 0;
  @state() private hubRequired: HubConfirmPolicy = undefined;
  @state() private choice: 'on' | 'off' = 'on';
  @state() private warningOpen = false;
  @state() private acknowledged = false;
  @state() private saving = false;
  @state() private saveError: string | null = null;
  @state() private savedNotice: string | null = null;

  private loadSeq = 0;
  private policyTimer: ReturnType<typeof setTimeout> | null = null;

  private readonly onVisibility = (): void => {
    if (document.visibilityState === 'visible') void this.refreshPolicy();
  };

  private readonly onFocus = (): void => {
    void this.refreshPolicy();
  };

  private clearPolicyTimer(): void {
    if (this.policyTimer !== null) clearTimeout(this.policyTimer);
    this.policyTimer = null;
  }

  override connectedCallback(): void {
    super.connectedCallback();
    document.addEventListener('visibilitychange', this.onVisibility);
    window.addEventListener('focus', this.onFocus);
    void this.load();
  }

  override willUpdate(changed: Map<string, unknown>): void {
    if (changed.has('preferences') && !this.loading) this.applyPreferences(this.preferences);
    // A Live on/off change invalidates any earlier policy answer at once.
    if (changed.has('liveEnabled') && changed.get('liveEnabled') !== undefined && !this.loading) {
      void this.refreshPolicy();
    }
  }

  override disconnectedCallback(): void {
    document.removeEventListener('visibilitychange', this.onVisibility);
    window.removeEventListener('focus', this.onFocus);
    this.clearPolicyTimer();
    this.loadSeq++;
    super.disconnectedCallback();
  }

  static override styles = css`
    :host {
      display: block;
    }
    .section-card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1.5rem;
      margin-bottom: 1.25rem;
      min-width: 0;
    }
    h2 {
      font-size: 1.0625rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0 0 0.375rem 0;
    }
    .section-desc,
    .note {
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      margin: 0 0 0.75rem 0;
      line-height: 1.5;
      overflow-wrap: anywhere;
    }
    fieldset {
      border: 0;
      padding: 0;
      margin: 0 0 0.75rem 0;
      min-width: 0;
    }
    legend {
      font-weight: 500;
      color: var(--scion-text);
      padding: 0;
      margin-bottom: 0.375rem;
    }
    label.choice {
      display: flex;
      align-items: flex-start;
      gap: 0.5rem;
      padding: 0.375rem 0;
      color: var(--scion-text);
      min-height: 2.75rem;
    }
    .effective {
      font-size: 0.875rem;
      color: var(--scion-text);
      margin: 0 0 0.75rem 0;
      line-height: 1.5;
    }
    .warning,
    .error,
    .success {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
      padding: 0.625rem 0.75rem;
      margin: 0 0 0.75rem 0;
      font-size: 0.875rem;
      line-height: 1.5;
      color: var(--scion-text);
      background: var(--scion-surface);
      overflow-wrap: anywhere;
    }
    .warning {
      border-color: var(--scion-warning-500);
    }
    .error {
      border-color: var(--scion-danger-500);
    }
    .success {
      border-color: var(--scion-success-500);
    }
    .actions {
      display: flex;
      flex-wrap: wrap;
      gap: 0.5rem;
      margin-top: 0.5rem;
    }
    button {
      min-height: 2.75rem;
      padding: 0 1rem;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border);
      background: var(--scion-surface);
      color: var(--scion-text);
      font: inherit;
      cursor: pointer;
    }
    button.primary {
      background: var(--scion-primary);
      border-color: var(--scion-primary);
      color: var(--scion-surface);
    }
    button[disabled] {
      opacity: 0.6;
      cursor: not-allowed;
    }
  `;

  private async fetchMe(): Promise<AuthMePayload | null> {
    const res = await apiFetch('/auth/me');
    if (!res.ok) return null;
    return (await res.json()) as AuthMePayload;
  }

  private applyMe(me: AuthMePayload): void {
    this.userId = me.id ?? this.userId;
    this.applyPreferences(me.preferences);
  }

  private applyPreferences(preferences: UserPreferences | undefined): void {
    this.saved = normalizeSavedConfirmPref(preferences?.voiceConfirmBeforeSending);
    const rev = preferences?.voicePrefRevision;
    this.revision = typeof rev === 'number' && Number.isInteger(rev) && rev >= 0 ? rev : 0;
    this.choice = this.saved === false ? 'off' : 'on';
  }

  /** Policy is re-read every time; any failure clears a prior verified answer. */
  private async refreshPolicy(): Promise<void> {
    const seq = ++this.loadSeq;
    this.hubRequired = undefined;
    this.clearPolicyTimer();
    if (!this.liveEnabled) return;
    try {
      const res = await apiFetch('/api/v1/voice/voices');
      if (seq !== this.loadSeq) return;
      if (res.ok) {
        const data = (await res.json()) as UserVoiceCatalogResponse;
        if (seq !== this.loadSeq) return;
        this.hubRequired = normalizeHubPolicy(data.confirm_hub_required);
      }
    } catch {
      if (seq !== this.loadSeq) return;
      this.hubRequired = undefined;
    }
    // Whatever the outcome, the answer expires and is re-read; an unknown
    // answer keeps retrying instead of waiting for a focus change.
    this.policyTimer = setTimeout(() => void this.refreshPolicy(), POLICY_FRESH_MS);
  }

  private async load(): Promise<void> {
    this.loading = true;
    this.loadError = null;
    try {
      await this.refreshPolicy();
      this.applyPreferences(this.preferences);
    } catch {
      this.loadError = 'Couldn’t load your voice confirmation preference.';
    } finally {
      this.loading = false;
    }
  }

  private selectChoice(next: 'on' | 'off'): void {
    if (!this.liveEnabled || this.saving) return;
    this.saveError = null;
    this.savedNotice = null;
    if (next === 'off' && this.saved !== false) {
      this.choice = 'off';
      this.warningOpen = true;
      this.acknowledged = false;
      return;
    }
    this.warningOpen = false;
    this.acknowledged = false;
    this.choice = next;
    if (next === 'on' && this.saved === false) void this.save(true);
  }

  private cancelOptOut(): void {
    this.warningOpen = false;
    this.acknowledged = false;
    this.choice = this.saved === false ? 'off' : 'on';
  }

  private async save(value: boolean): Promise<void> {
    if (!this.userId || this.saving || !this.liveEnabled) return;
    this.saving = true;
    this.saveError = null;
    this.savedNotice = null;
    try {
      const res = await apiFetch(`/api/v1/users/${encodeURIComponent(this.userId)}`, {
        method: 'PATCH',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(buildConfirmPatch(value, this.revision)),
      });
      if (!res.ok) {
        await this.handleSaveFailure(res);
        return;
      }
      // Success is only reported after the Hub's stored value is read back.
      const me = await this.fetchMe();
      if (!me || normalizeSavedConfirmPref(me.preferences?.voiceConfirmBeforeSending) !== value) {
        if (me) this.applyMe(me);
        this.saveError =
          'Couldn’t confirm the change was saved. Your current setting is shown; check it and try again.';
        this.warningOpen = false;
        this.acknowledged = false;
        return;
      }
      this.applyMe(me);
      this.warningOpen = false;
      this.acknowledged = false;
      this.savedNotice = value
        ? 'Saved. Live will read each message back and wait for your confirmation.'
        : 'Saved. Confirmation is off in your preferences.';
      await this.refreshPolicy();
    } catch {
      this.saveError = 'Couldn’t save the change. Your previous setting is unchanged.';
      this.cancelOptOut();
    } finally {
      this.saving = false;
    }
  }

  private async handleSaveFailure(res: Response): Promise<void> {
    const { message, reason } = await errorReason(res);
    this.warningOpen = false;
    this.acknowledged = false;
    if (res.status === 409 && reason === 'preference_revision_conflict') {
      try {
        const me = await this.fetchMe();
        if (me) this.applyMe(me);
      } catch {
        // Keep the previous values; the error below still tells the truth.
      }
      this.saveError =
        'Your voice preference changed in another session. The current setting is shown; nothing was saved. Try again.';
      return;
    }
    if (res.status === 409 && reason === 'live_disabled') {
      this.choice = this.saved === false ? 'off' : 'on';
      this.saveError = 'Live is turned off, so this setting is unchanged.';
      return;
    }
    this.choice = this.saved === false ? 'off' : 'on';
    this.saveError = message
      ? `Couldn’t save: ${message}. Your previous setting is unchanged.`
      : 'Couldn’t save the change. Your previous setting is unchanged.';
  }

  private renderEffective() {
    const state = resolveEffectiveConfirm(this.saved, this.hubRequired);
    switch (state) {
      case 'forced_on_saved_off':
        return html`<p class="effective" data-effective="forced_on_saved_off" role="status">
          <strong>Effective: On.</strong> ${VOICE_CONFIRM_HUB_REQUIRED_COPY} Your saved preference
          (Off) is kept.
        </p>`;
      case 'forced_on':
        return html`<p class="effective" data-effective="forced_on" role="status">
          <strong>Effective: On.</strong> ${VOICE_CONFIRM_HUB_REQUIRED_COPY}
        </p>`;
      case 'off':
        return html`<p class="effective" data-effective="off" role="status">
          <strong>Effective: Off.</strong> A verified request can send immediately.
        </p>`;
      case 'saved_off_unverified':
        return html`<p class="effective" data-effective="saved_off_unverified" role="status">
          ${VOICE_CONFIRM_UNVERIFIED_COPY}
        </p>`;
      default:
        return html`<p class="effective" data-effective="on">
          <strong>Effective: On.</strong>
          ${this.saved === null ? 'Default.' : 'Saved preference: On.'}
        </p>`;
    }
  }

  override render() {
    if (this.loading) {
      return html`<div class="section-card" data-voice-confirm-loading>
        <h2>Confirm before sending</h2>
        <p class="section-desc" role="status">Loading…</p>
      </div>`;
    }
    const disabled = !this.liveEnabled || this.saving || !this.userId;
    return html`
      <div class="section-card" data-voice-confirm>
        <h2 id="voice-confirm-heading">Confirm before sending</h2>
        <p class="section-desc">
          Read the recipient and message aloud and wait for my confirmation.
          ${VOICE_CONFIRM_NEARBY_DISCLOSURE}
        </p>
        ${this.loadError
          ? html`<p class="error" role="alert" data-voice-confirm-load-error>${this.loadError}</p>`
          : html`
              ${this.liveEnabled
                ? nothing
                : html`<p class="note" data-voice-confirm-live-disabled role="status">
                    Live is turned off, so this setting can’t be changed. Your saved choice is
                    unchanged.
                  </p>`}
              ${this.renderEffective()}
              <fieldset aria-describedby="voice-confirm-heading" ?disabled=${disabled}>
                <legend>Your preference</legend>
                <label class="choice">
                  <input
                    type="radio"
                    name="voice-confirm"
                    value="on"
                    data-voice-confirm-on
                    .checked=${this.choice === 'on'}
                    ?disabled=${disabled}
                    @change=${(): void => this.selectChoice('on')}
                  />
                  <span>On (default)</span>
                </label>
                <label class="choice">
                  <input
                    type="radio"
                    name="voice-confirm"
                    value="off"
                    data-voice-confirm-off
                    .checked=${this.choice === 'off'}
                    ?disabled=${disabled}
                    @change=${(): void => this.selectChoice('off')}
                  />
                  <span>Off</span>
                </label>
              </fieldset>
              ${this.warningOpen
                ? html`<div
                    class="warning"
                    role="alertdialog"
                    aria-label="Turn off confirmation"
                    data-voice-confirm-warning
                  >
                    <p data-voice-confirm-warning-text>${VOICE_CONFIRM_OPT_OUT_WARNING}</p>
                    <label class="choice">
                      <input
                        type="checkbox"
                        data-voice-confirm-ack
                        .checked=${this.acknowledged}
                        ?disabled=${this.saving}
                        @change=${(e: Event): void => {
                          this.acknowledged = (e.target as HTMLInputElement).checked;
                        }}
                      />
                      <span>I understand</span>
                    </label>
                    <div class="actions">
                      <button
                        type="button"
                        class="primary"
                        data-voice-confirm-confirm-off
                        ?disabled=${!this.acknowledged || this.saving}
                        @click=${(): void => void this.save(false)}
                      >
                        ${this.saving ? 'Saving…' : 'Turn off confirmation'}
                      </button>
                      <button
                        type="button"
                        data-voice-confirm-cancel
                        ?disabled=${this.saving}
                        @click=${(): void => this.cancelOptOut()}
                      >
                        Cancel
                      </button>
                    </div>
                  </div>`
                : nothing}
              ${this.saveError
                ? html`<p class="error" role="alert" data-voice-confirm-error>${this.saveError}</p>`
                : nothing}
              ${this.savedNotice
                ? html`<p class="success" role="status" data-voice-confirm-saved>
                    ${this.savedNotice}
                  </p>`
                : nothing}
            `}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-profile-voice-confirm': ScionProfileVoiceConfirm;
  }
}
