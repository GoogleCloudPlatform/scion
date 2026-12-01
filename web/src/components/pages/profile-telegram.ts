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
 * Profile Telegram linking page
 *
 * When opened via the bot's registration link (?code=...), pre-fills the code
 * and requires explicit user confirmation before submitting POST
 * /api/v1/telegram/link/verify. Otherwise shows the same manual code-entry form.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, state } from 'lit/decorators.js';
import QRCode from 'qrcode';
import { apiFetch, extractApiError } from '../../client/api.js';

@customElement('scion-page-profile-telegram')
export class ScionPageProfileTelegram extends LitElement {
  @state()
  private _code = '';

  @state()
  private _status: 'idle' | 'submitting' | 'success' | 'error' = 'idle';

  @state()
  private _message = '';

  @state()
  private _prefilledFromLink = false;

  @state()
  private _qrDataUrl = '';

  override connectedCallback(): void {
    super.connectedCallback();
    const params = new URLSearchParams(window.location.search);
    const code = params.get('code');
    if (code) {
      this._code = code
        .toUpperCase()
        .replace(/[^A-Z0-9]/g, '')
        .slice(0, 6);
      if (this._code.length === 6) {
        this._prefilledFromLink = true;
      }
    }
  }

  override willUpdate(changedProperties: Map<PropertyKey, unknown>): void {
    if (changedProperties.has('_code')) {
      void this._generateQrCode();
    }
  }

  private _buildRegistrationUrl(): string {
    const base = `${window.location.origin}/profile/telegram`;
    if (this._code.length === 6) {
      return `${base}?code=${this._code}`;
    }
    return base;
  }

  private async _generateQrCode(): Promise<void> {
    const url = this._buildRegistrationUrl();
    try {
      const qrDataUrl = await QRCode.toDataURL(url, {
        width: 200,
        margin: 2,
        errorCorrectionLevel: 'M',
        color: {
          dark: '#1e293b',
          light: '#ffffff',
        },
      });
      if (url === this._buildRegistrationUrl()) {
        this._qrDataUrl = qrDataUrl;
      }
    } catch {
      if (url === this._buildRegistrationUrl()) {
        this._qrDataUrl = '';
      }
    }
  }

  private async _verifyCode(code: string): Promise<void> {
    this._status = 'submitting';
    try {
      const resp = await apiFetch('/api/v1/telegram/link/verify', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ code }),
      });

      if (resp.ok) {
        await resp.json().catch(() => null);
        this._status = 'success';
        this._message =
          'Telegram account linked successfully! You can close this page and return to Telegram.';
        this._code = '';
        this._prefilledFromLink = false;
      } else {
        this._status = 'error';
        this._message = await extractApiError(
          resp,
          'Code not found or expired. Please try again with a new code from the bot.'
        );
      }
    } catch {
      this._status = 'error';
      this._message = 'Failed to connect to the server. Please try again.';
    }
  }

  static override styles = css`
    :host {
      display: block;
    }

    .page-header {
      display: flex;
      align-items: flex-start;
      justify-content: space-between;
      margin-bottom: 1.5rem;
      gap: 1rem;
    }

    .page-header-info h1 {
      font-size: 1.5rem;
      font-weight: 700;
      color: var(--scion-text, #1e293b);
      margin: 0 0 0.25rem 0;
    }

    .page-header-info p {
      color: var(--scion-text-muted, #64748b);
      font-size: 0.875rem;
      margin: 0;
    }

    .settings-card {
      background: var(--scion-surface, #ffffff);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius-lg);
      padding: 1.5rem;
      margin-bottom: 1.5rem;
    }

    .section-title {
      font-size: 1rem;
      font-weight: 600;
      color: var(--scion-text, #1e293b);
      margin: 0 0 1rem 0;
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .section-title sl-icon {
      font-size: 1.125rem;
      color: var(--scion-text-muted, #64748b);
    }

    .instructions {
      font-size: 0.875rem;
      color: var(--scion-text-muted, #64748b);
      margin: 0 0 1.25rem 0;
      line-height: 1.6;
    }

    .instructions ol {
      margin: 0.5rem 0;
      padding-left: 1.25rem;
    }

    .instructions li {
      margin-bottom: 0.375rem;
    }

    .confirm-notice {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      margin: 0 0 1rem 0;
      padding: 0.625rem 0.875rem;
      border-radius: calc(var(--scion-radius) * 0.75);
      font-size: 0.8125rem;
      background: var(--sl-color-primary-50, #eff6ff);
      color: var(--sl-color-primary-700, #1d4ed8);
      border: 1px solid var(--sl-color-primary-200, #bfdbfe);
    }

    .confirm-notice sl-icon {
      font-size: 1rem;
      flex-shrink: 0;
    }

    .code-form {
      display: flex;
      align-items: flex-end;
      gap: 0.75rem;
    }

    .code-input {
      flex: 0 0 auto;
    }

    .code-input sl-input::part(form-control-label) {
      position: absolute;
      width: 1px;
      height: 1px;
      padding: 0;
      margin: -1px;
      overflow: hidden;
      clip: rect(0 0 0 0);
      clip-path: inset(50%);
      white-space: nowrap;
      border: 0;
    }

    .code-input sl-input::part(input) {
      font-family: monospace;
      font-size: 1.25rem;
      letter-spacing: 0.25em;
      text-transform: uppercase;
      text-align: center;
    }

    .result-message {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      margin-top: 1rem;
      padding: 0.625rem 0.875rem;
      border-radius: calc(var(--scion-radius) * 0.75);
      font-size: 0.8125rem;
    }

    .result-message sl-icon {
      font-size: 1rem;
      flex-shrink: 0;
    }

    .result-success {
      background: var(--sl-color-success-50, #f0fdf4);
      color: var(--sl-color-success-700, #15803d);
      border: 1px solid var(--sl-color-success-200, #bbf7d0);
    }

    .result-error {
      background: var(--sl-color-danger-50, #fef2f2);
      color: var(--sl-color-danger-700, #b91c1c);
      border: 1px solid var(--sl-color-danger-200, #fecaca);
    }

    .qr-section {
      display: flex;
      align-items: flex-start;
      gap: 1.5rem;
      margin-bottom: 1.25rem;
    }

    .qr-code {
      flex-shrink: 0;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius);
      padding: 0.5rem;
      background: #ffffff;
    }

    .qr-code img {
      display: block;
      width: 160px;
      height: 160px;
    }

    .qr-info {
      flex: 1;
      min-width: 0;
    }

    .qr-info p {
      font-size: 0.8125rem;
      color: var(--scion-text-muted, #64748b);
      margin: 0 0 0.75rem 0;
      line-height: 1.5;
    }

    .registration-link {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      background: var(--scion-bg, #f8fafc);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: calc(var(--scion-radius) * 0.75);
      padding: 0.5rem 0.75rem;
      font-size: 0.75rem;
      font-family: monospace;
      word-break: break-all;
      color: var(--scion-text, #1e293b);
    }

    .registration-link a {
      color: var(--sl-color-primary-600, #2563eb);
      text-decoration: none;
      word-break: break-all;
    }

    .registration-link a:hover {
      text-decoration: underline;
    }

    @media (max-width: 480px) {
      .qr-section {
        flex-direction: column;
        align-items: center;
      }

      .qr-info {
        text-align: center;
      }
    }
  `;

  private _handleInput(e: Event): void {
    const input = e.target as HTMLInputElement & { value: string };
    this._code = input.value
      .toUpperCase()
      .replace(/[^A-Z0-9]/g, '')
      .slice(0, 6);
    input.value = this._code;
    this._prefilledFromLink = false;
    if (this._status === 'error' || this._status === 'success') {
      this._status = 'idle';
      this._message = '';
    }
  }

  private async _handleSubmit(e: Event): Promise<void> {
    e.preventDefault();
    if (this._status === 'submitting') return;
    if (this._code.length !== 6) {
      this._status = 'error';
      this._message = 'Please enter the full 6-character code.';
      return;
    }
    this._message = '';
    await this._verifyCode(this._code);
  }

  private _renderQrCode(): TemplateResult | typeof nothing {
    if (!this._qrDataUrl) return nothing;

    const url = this._buildRegistrationUrl();

    return html`
      <div class="qr-section">
        <div class="qr-code">
          <img src=${this._qrDataUrl} alt="QR code for Telegram registration" />
        </div>
        <div class="qr-info">
          <p>Scan this QR code with your phone to open the registration link directly.</p>
          <div class="registration-link">
            <sl-icon
              name="link-45deg"
              aria-hidden="true"
              style="flex-shrink:0;font-size:0.875rem;"
            ></sl-icon>
            <a href=${url}>${url}</a>
          </div>
        </div>
      </div>
    `;
  }

  override render(): TemplateResult {
    return html`
      <div class="page-header">
        <div class="page-header-info">
          <h1>Telegram</h1>
          <p>Link your Telegram account to receive notifications and interact with agents.</p>
        </div>
      </div>

      <div class="settings-card">
        <h2 class="section-title">
          <sl-icon name="link-45deg" aria-hidden="true"></sl-icon>
          Link Telegram Account
        </h2>

        ${this._renderQrCode()}

        <div class="instructions">
          <ol>
            <li>Open a direct message with the Scion Telegram bot</li>
            <li>Send <strong>/register</strong> to the bot</li>
            <li>
              Open the verification link from the bot (or enter the 6-character code below, or scan
              the QR code above on the device where you received the link)
            </li>
            <li>Review the code and click <strong>Link Account</strong> to confirm</li>
          </ol>
        </div>

        ${this._prefilledFromLink && this._status !== 'success'
          ? html`
              <div class="confirm-notice" role="status">
                <sl-icon name="info-circle" aria-hidden="true"></sl-icon>
                <span>
                  Confirm that you requested this link in Telegram, review the code below, and click
                  <strong>Link Account</strong> to continue.
                </span>
              </div>
            `
          : nothing}

        <form class="code-form" @submit=${this._handleSubmit}>
          <div class="code-input">
            <sl-input
              label="6-character verification code"
              placeholder="XXXXXX"
              maxlength="6"
              size="large"
              style="width: 12rem"
              .value=${this._code}
              @sl-input=${this._handleInput}
              ?disabled=${this._status === 'submitting'}
            ></sl-input>
          </div>
          <sl-button
            variant="primary"
            type="submit"
            ?loading=${this._status === 'submitting'}
            ?disabled=${this._code.length !== 6 || this._status === 'submitting'}
          >
            Link Account
          </sl-button>
        </form>

        ${this._status === 'success'
          ? html`
              <div class="result-message result-success" role="status">
                <sl-icon name="check-circle" aria-hidden="true"></sl-icon>
                ${this._message}
              </div>
            `
          : nothing}
        ${this._status === 'error'
          ? html`
              <div class="result-message result-error" role="alert">
                <sl-icon name="exclamation-circle" aria-hidden="true"></sl-icon>
                ${this._message}
              </div>
            `
          : nothing}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-profile-telegram': ScionPageProfileTelegram;
  }
}
