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
 * Admin dialog to view (and optionally unlink) a user's linked external
 * identities (`hub.multi_identity`, ptone/scion#12661).
 */

import { LitElement, html, css, nothing, type PropertyValues, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch } from '../../client/api.js';
import type { AdminUser } from '../../shared/types.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from './dialog-keyboard.js';
import { formatInstant, formatRelative } from '../../utils/time.js';
import {
  parseMultiIdentityApiError,
  type LinkedIdentityView,
  type ListIdentitiesResponse,
} from '../../shared/multi-identity-types.js';

@customElement('scion-admin-user-identities-dialog')
export class ScionAdminUserIdentitiesDialog extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);

  @property({ attribute: false })
  user: AdminUser | null = null;

  @property({ type: Boolean })
  canUnlink = false;

  @state() private _identities: LinkedIdentityView[] = [];
  @state() private _loading = false;
  @state() private _error: string | null = null;

  @state() private _unlinkTarget: LinkedIdentityView | null = null;
  @state() private _unlinkNewPrimaryId = '';
  @state() private _unlinkSubmitting = false;
  @state() private _unlinkError: string | null = null;

  static override styles = [
    keyboardSafeDialogStyles,
    css`
      :host {
        display: block;
      }

      .dialog-body {
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }

      .loading-row {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        font-size: 0.875rem;
        color: var(--scion-text-muted, #64748b);
        padding: 0.5rem 0;
      }

      .identity-row {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.75rem;
        padding: 0.75rem 0.875rem;
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius, 0.5rem);
        background: var(--scion-bg-subtle, #f8fafc);
        flex-wrap: wrap;
      }

      .identity-info {
        display: flex;
        flex-direction: column;
        gap: 0.25rem;
        min-width: 0;
        flex: 1 1 12rem;
      }

      .identity-email-row {
        display: flex;
        align-items: center;
        gap: 0.375rem;
        flex-wrap: wrap;
      }

      .identity-email {
        font-size: 0.875rem;
        font-weight: 600;
        color: var(--scion-text, #1e293b);
        word-break: break-word;
      }

      .identity-meta {
        font-size: 0.75rem;
        color: var(--scion-text-muted, #64748b);
        display: flex;
        flex-wrap: wrap;
        gap: 0.75rem;
      }

      .unlink-confirm-box {
        padding: 0.875rem;
        border: 1px solid var(--scion-error-border, #fecaca);
        border-radius: var(--scion-radius, 0.5rem);
        background: var(--scion-error-bg, #fef2f2);
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }

      .unlink-confirm-text {
        margin: 0;
        font-size: 0.8125rem;
        color: var(--scion-text, #1e293b);
      }

      .unlink-confirm-actions {
        display: flex;
        gap: 0.5rem;
        justify-content: flex-end;
      }

      .empty-text {
        margin: 0;
        font-size: 0.875rem;
        color: var(--scion-text-muted, #64748b);
      }
    `,
  ];

  protected override updated(changed: PropertyValues): void {
    if (changed.has('user')) {
      this._unlinkTarget = null;
      this._unlinkNewPrimaryId = '';
      this._unlinkError = null;
      if (this.user) {
        void this._loadIdentities(this.user.id);
      } else {
        this._identities = [];
        this._error = null;
      }
    }
  }

  private async _loadIdentities(userId: string): Promise<void> {
    this._loading = true;
    this._error = null;
    try {
      const res = await apiFetch(`/api/v1/admin/users/${encodeURIComponent(userId)}/identities`);
      if (!res.ok) {
        const parsed = await parseMultiIdentityApiError(res, 'Failed to load linked identities');
        if (this.user?.id !== userId) return;
        this._error = parsed.message;
        return;
      }
      const data = (await res.json()) as ListIdentitiesResponse;
      if (this.user?.id !== userId) return;
      this._identities = Array.isArray(data.identities) ? data.identities : [];
    } catch {
      if (this.user?.id !== userId) return;
      this._error = 'Failed to load linked identities';
    } finally {
      if (this.user?.id === userId) {
        this._loading = false;
      }
    }
  }

  private _startUnlink(identity: LinkedIdentityView): void {
    this._unlinkTarget = identity;
    this._unlinkError = null;
    if (identity.isPrimary) {
      const replacement = this._identities.find((id) => id.id !== identity.id && id.emailVerified);
      this._unlinkNewPrimaryId = replacement?.id ?? '';
    } else {
      this._unlinkNewPrimaryId = '';
    }
  }

  private async _confirmUnlink(): Promise<void> {
    const user = this.user;
    const target = this._unlinkTarget;
    if (!user || !target) return;
    if (target.isPrimary && !this._unlinkNewPrimaryId) {
      this._unlinkError = 'Select a replacement primary identity before unlinking.';
      return;
    }
    this._unlinkSubmitting = true;
    this._unlinkError = null;
    try {
      const body =
        target.isPrimary && this._unlinkNewPrimaryId
          ? JSON.stringify({ newPrimaryIdentityId: this._unlinkNewPrimaryId })
          : undefined;
      const res = await apiFetch(
        `/api/v1/admin/users/${encodeURIComponent(user.id)}/identities/${encodeURIComponent(target.id)}`,
        body
          ? { method: 'DELETE', headers: { 'Content-Type': 'application/json' }, body }
          : { method: 'DELETE' }
      );
      if (!res.ok) {
        const parsed = await parseMultiIdentityApiError(res, 'Failed to unlink identity');
        this._unlinkError = parsed.message;
        return;
      }
      this._unlinkTarget = null;
      this._unlinkNewPrimaryId = '';
      await this._loadIdentities(user.id);
      this.dispatchEvent(
        new CustomEvent('admin-identities-changed', {
          detail: { userId: user.id, unlinkedEmail: target.email },
          bubbles: true,
          composed: true,
        })
      );
    } catch {
      this._unlinkError = 'Failed to unlink identity';
    } finally {
      this._unlinkSubmitting = false;
    }
  }

  private _emitClose(): void {
    if (this._unlinkSubmitting) return;
    this.dispatchEvent(new CustomEvent('dialog-close', { bubbles: true, composed: true }));
  }

  override render(): TemplateResult | typeof nothing {
    if (!this.user) return nothing;
    const onlyOne = this._identities.length <= 1;

    return html`
      <sl-dialog
        label="Linked Identities — ${this.user.displayName || this.user.email}"
        open
        style="--width: 42rem;"
        data-testid="admin-user-identities-dialog"
        @sl-request-close=${(e: Event): void => {
          if (e.target !== e.currentTarget) return;
          if (this._unlinkSubmitting) {
            e.preventDefault();
            return;
          }
          this._emitClose();
        }}
      >
        <div class="dialog-body">
          ${this._loading
            ? html`
                <div class="loading-row">
                  <sl-spinner></sl-spinner>
                  Loading linked identities…
                </div>
              `
            : this._error
              ? html`
                  <sl-alert variant="danger" open>
                    <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                    ${this._error}
                  </sl-alert>
                `
              : this._identities.length === 0
                ? html`<p class="empty-text">No external Google identities linked to this user.</p>`
                : this._identities.map((id) => {
                    const linkedLabel = id.createdAt ? formatInstant(id.createdAt, 'date') : '';
                    const lastLoginLabel = id.lastLoginAt
                      ? formatRelative(id.lastLoginAt)
                      : 'Never';
                    return html`
                      <div class="identity-row" data-testid="admin-identity-row">
                        <div class="identity-info">
                          <div class="identity-email-row">
                            <sl-icon
                              name=${id.provider === 'google' ? 'google' : 'link-45deg'}
                            ></sl-icon>
                            <span class="identity-email">${id.email}</span>
                            ${id.isPrimary
                              ? html`<sl-badge variant="primary" pill>Primary</sl-badge>`
                              : nothing}
                            ${id.emailVerified
                              ? html`<sl-badge variant="success" pill>Verified</sl-badge>`
                              : html`<sl-badge variant="warning" pill>Unverified</sl-badge>`}
                            ${id.hostedDomain
                              ? html`<sl-badge variant="neutral" pill>${id.hostedDomain}</sl-badge>`
                              : nothing}
                          </div>
                          <div class="identity-meta">
                            <span>Provider: ${id.provider}</span>
                            ${linkedLabel ? html`<span>Linked ${linkedLabel}</span>` : nothing}
                            <span>Last sign-in: ${lastLoginLabel}</span>
                          </div>
                        </div>
                        ${this.canUnlink
                          ? html`
                              <sl-button
                                size="small"
                                variant="danger"
                                outline
                                data-testid="admin-unlink-btn"
                                title=${onlyOne
                                  ? 'Cannot unlink the last remaining identity'
                                  : `Unlink ${id.email}`}
                                ?disabled=${onlyOne || this._unlinkSubmitting}
                                @click=${(): void => this._startUnlink(id)}
                              >
                                <sl-icon slot="prefix" name="trash"></sl-icon>
                                Unlink
                              </sl-button>
                            `
                          : nothing}
                      </div>
                    `;
                  })}
          ${this._unlinkTarget
            ? html`
                <div class="unlink-confirm-box" data-testid="admin-unlink-confirm">
                  <p class="unlink-confirm-text">
                    Confirm unlinking <strong>${this._unlinkTarget.email}</strong> from
                    <strong>${this.user.email}</strong>. Active sessions using this identity will be
                    invalidated immediately.
                  </p>
                  ${this._unlinkTarget.isPrimary
                    ? html`
                        <sl-select
                          size="small"
                          label="Replacement primary identity"
                          .value=${this._unlinkNewPrimaryId}
                          ?disabled=${this._unlinkSubmitting}
                          @sl-change=${(e: Event): void => {
                            this._unlinkNewPrimaryId = (
                              e.target as HTMLElement & { value: string }
                            ).value;
                          }}
                        >
                          ${this._identities
                            .filter((id) => id.id !== this._unlinkTarget?.id && id.emailVerified)
                            .map((id) => html`<sl-option value=${id.id}>${id.email}</sl-option>`)}
                        </sl-select>
                      `
                    : nothing}
                  ${this._unlinkError
                    ? html`
                        <sl-alert variant="danger" open>
                          <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                          ${this._unlinkError}
                        </sl-alert>
                      `
                    : nothing}
                  <div class="unlink-confirm-actions">
                    <sl-button
                      size="small"
                      variant="default"
                      ?disabled=${this._unlinkSubmitting}
                      @click=${(): void => {
                        this._unlinkTarget = null;
                        this._unlinkError = null;
                      }}
                    >
                      Cancel
                    </sl-button>
                    <sl-button
                      size="small"
                      variant="danger"
                      data-testid="admin-confirm-unlink-btn"
                      ?loading=${this._unlinkSubmitting}
                      ?disabled=${this._unlinkSubmitting ||
                      (this._unlinkTarget.isPrimary && !this._unlinkNewPrimaryId)}
                      @click=${(): void => {
                        void this._confirmUnlink();
                      }}
                    >
                      Confirm Unlink
                    </sl-button>
                  </div>
                </div>
              `
            : nothing}
        </div>
        <sl-button slot="footer" variant="default" @click=${(): void => this._emitClose()}>
          Close
        </sl-button>
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-admin-user-identities-dialog': ScionAdminUserIdentitiesDialog;
  }
}
