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
 * Linked Identities card for Profile Settings (`hub.multi_identity`, ptone/scion#12661).
 *
 * Lists the user's linked external identities, supports linking another Google
 * account, promoting an identity to primary, unlinking with last-identity and
 * primary-replacement guards, and the two-step self-service duplicate-account
 * merge flow (hidden when `allow_self_service_merge` is disabled).
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, state } from 'lit/decorators.js';

import { apiFetch } from '../../client/api.js';
import { loadPage, replaceSearch } from '../../client/navigation.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from './dialog-keyboard.js';
import { formatInstant, formatRelative } from '../../utils/time.js';
import {
  mergeConflictKey,
  multiIdentityCallbackErrorMessage,
  nonZeroMergeCounts,
  parseMultiIdentityApiError,
  type LinkedIdentityView,
  type LinkStartResponse,
  type ListIdentitiesResponse,
  type MergeCommitResponse,
  type MergePreviewResponse,
  type UnlinkResponse,
} from '../../shared/multi-identity-types.js';

@customElement('scion-linked-identities-card')
export class ScionLinkedIdentitiesCard extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);

  @state() private _identities: LinkedIdentityView[] = [];
  @state() private _loading = true;
  @state() private _loadError: string | null = null;
  @state() private _allowSelfServiceMerge = false;

  @state() private _actionBusy = false;
  @state() private _feedback: {
    variant: 'success' | 'danger' | 'warning';
    message: string;
    showMergeCta?: boolean;
  } | null = null;
  @state() private _reauthUrl: string | null = null;

  // Unlink dialog state
  @state() private _unlinkTarget: LinkedIdentityView | null = null;
  @state() private _unlinkNewPrimaryId = '';
  @state() private _unlinkError: string | null = null;
  @state() private _unlinkSubmitting = false;

  // Self-service merge preview/commit dialog state
  @state() private _mergeTicketId: string | null = null;
  @state() private _mergePreview: MergePreviewResponse | null = null;
  @state() private _mergePreviewLoading = false;
  @state() private _mergePreviewError: string | null = null;
  @state() private _mergeResolutions: Record<string, string> = {};
  @state() private _mergeCommitting = false;
  @state() private _mergeCommitError: string | null = null;

  /**
   * Navigation hook for full-page OAuth redirects (`authorizeUrl`, `reauthUrl`).
   * Overrideable in unit tests.
   */
  navigateToUrl: (url: string) => void = (url: string) => {
    loadPage(url);
  };

  static override styles = [
    keyboardSafeDialogStyles,
    css`
      :host {
        display: block;
      }

      .settings-card {
        background: var(--scion-surface, #ffffff);
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius-lg, 0.75rem);
        padding: 1.5rem;
        margin-bottom: 1.5rem;
      }

      .section-title {
        font-size: 1rem;
        font-weight: 600;
        color: var(--scion-text, #1e293b);
        margin: 0 0 0.5rem 0;
        display: flex;
        align-items: center;
        gap: 0.5rem;
      }

      .section-title > sl-icon {
        color: var(--scion-text-muted, #64748b);
      }

      .section-description {
        font-size: 0.8125rem;
        color: var(--scion-text-muted, #64748b);
        margin: 0 0 1rem 0;
        line-height: 1.5;
      }

      .card-actions {
        display: flex;
        flex-wrap: wrap;
        gap: 0.5rem;
        margin-bottom: 1rem;
      }

      .feedback-banner {
        margin-bottom: 1rem;
      }

      .feedback-cta {
        margin-top: 0.5rem;
      }

      .loading-row {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        font-size: 0.875rem;
        color: var(--scion-text-muted, #64748b);
        padding: 0.75rem 0;
      }

      .identity-list {
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }

      .identity-row {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 1rem;
        padding: 0.875rem 1rem;
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius, 0.5rem);
        background: var(--scion-bg-subtle, #f8fafc);
        flex-wrap: wrap;
      }

      .identity-main {
        display: flex;
        align-items: center;
        gap: 0.75rem;
        min-width: 0;
        flex: 1 1 14rem;
      }

      .identity-avatar {
        width: 2rem;
        height: 2rem;
        border-radius: var(--scion-radius-full, 9999px);
        background: var(--scion-surface, #ffffff);
        border: 1px solid var(--scion-border, #e2e8f0);
        display: flex;
        align-items: center;
        justify-content: center;
        flex-shrink: 0;
        overflow: hidden;
        color: var(--scion-text-muted, #64748b);
      }

      .identity-avatar img {
        width: 100%;
        height: 100%;
        object-fit: cover;
      }

      .identity-info {
        min-width: 0;
        display: flex;
        flex-direction: column;
        gap: 0.25rem;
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

      .identity-actions {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        flex-shrink: 0;
      }

      .empty-identities {
        font-size: 0.875rem;
        color: var(--scion-text-muted, #64748b);
        padding: 0.75rem 0;
      }

      .dialog-body {
        display: flex;
        flex-direction: column;
        gap: 1rem;
      }

      .dialog-text {
        margin: 0;
        font-size: 0.875rem;
        color: var(--scion-text, #1e293b);
        line-height: 1.5;
      }

      .merge-summary-grid {
        display: grid;
        grid-template-columns: repeat(auto-fit, minmax(12rem, 1fr));
        gap: 0.75rem;
      }

      .merge-account-box {
        padding: 0.75rem;
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius, 0.5rem);
        background: var(--scion-bg-subtle, #f8fafc);
      }

      .merge-account-label {
        font-size: 0.75rem;
        font-weight: 600;
        text-transform: uppercase;
        letter-spacing: 0.03em;
        color: var(--scion-text-muted, #64748b);
        margin-bottom: 0.25rem;
      }

      .merge-account-email {
        font-size: 0.875rem;
        font-weight: 600;
        color: var(--scion-text, #1e293b);
        word-break: break-word;
      }

      .merge-account-role {
        font-size: 0.75rem;
        color: var(--scion-text-muted, #64748b);
        margin-top: 0.125rem;
      }

      .merge-counts-list {
        margin: 0;
        padding: 0;
        list-style: none;
        display: grid;
        grid-template-columns: repeat(auto-fit, minmax(12rem, 1fr));
        gap: 0.375rem 1rem;
        font-size: 0.8125rem;
      }

      .merge-counts-list li {
        display: flex;
        justify-content: space-between;
        gap: 0.5rem;
        padding: 0.25rem 0;
        border-bottom: 1px solid var(--scion-border-subtle, #f1f5f9);
      }

      .merge-count-warning {
        color: var(--scion-warning-text, #92400e);
        font-weight: 500;
      }

      .conflict-list {
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }

      .conflict-item {
        display: flex;
        flex-direction: column;
        gap: 0.375rem;
        padding: 0.625rem 0.75rem;
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius, 0.5rem);
      }

      .conflict-title {
        font-size: 0.8125rem;
        font-weight: 600;
        color: var(--scion-text, #1e293b);
      }

      .section-subheading {
        font-size: 0.8125rem;
        font-weight: 600;
        color: var(--scion-text, #1e293b);
        margin: 0 0 0.375rem 0;
      }

      .warning-list {
        margin: 0;
        padding-left: 1.25rem;
        font-size: 0.8125rem;
      }
    `,
  ];

  override connectedCallback(): void {
    super.connectedCallback();
    void this._init();
  }

  private async _init(): Promise<void> {
    const callbackResult = this._consumeCallbackParams();
    await this.loadIdentities();

    if (callbackResult.mergeTicket) {
      await this._loadSelfServiceMergePreview(callbackResult.mergeTicket);
    }
  }

  /**
   * Read and strip one-time OAuth callback query parameters (`linked`,
   * `link_error`, `merge_ticket`, `merge_error`) from the URL so single-use
   * tickets and error codes do not linger in browser history.
   */
  private _consumeCallbackParams(): { mergeTicket: string | null } {
    const url = new URL(window.location.href);
    const linked = url.searchParams.get('linked');
    const linkError = url.searchParams.get('link_error');
    const mergeTicket = url.searchParams.get('merge_ticket');
    const mergeError = url.searchParams.get('merge_error');

    let changed = false;
    if (linked !== null) {
      url.searchParams.delete('linked');
      changed = true;
      if (linked === 'success') {
        this._feedback = {
          variant: 'success',
          message: 'Google account linked to your profile.',
        };
      }
    }
    if (linkError !== null) {
      url.searchParams.delete('link_error');
      changed = true;
      this._feedback = {
        variant: 'danger',
        message: multiIdentityCallbackErrorMessage(linkError),
        showMergeCta: linkError === 'identity_already_claimed',
      };
    }
    if (mergeTicket !== null) {
      url.searchParams.delete('merge_ticket');
      changed = true;
    }
    if (mergeError !== null) {
      url.searchParams.delete('merge_error');
      changed = true;
      this._feedback = {
        variant: 'danger',
        message: multiIdentityCallbackErrorMessage(mergeError),
      };
    }

    if (changed) {
      replaceSearch(url.searchParams);
    }

    return { mergeTicket };
  }

  async loadIdentities(): Promise<void> {
    this._loading = true;
    this._loadError = null;
    try {
      const res = await apiFetch('/api/v1/users/me/identities');
      if (!res.ok) {
        const parsed = await parseMultiIdentityApiError(res, 'Failed to load linked identities');
        this._loadError = parsed.message;
        return;
      }
      const data = (await res.json()) as ListIdentitiesResponse;
      this._identities = Array.isArray(data.identities) ? data.identities : [];
      this._allowSelfServiceMerge = data.allowSelfServiceMerge === true;
    } catch {
      this._allowSelfServiceMerge = false;
      this._loadError = 'Failed to load linked identities';
    } finally {
      this._loading = false;
    }
  }

  private async _handleLinkStart(): Promise<void> {
    this._actionBusy = true;
    this._feedback = null;
    this._reauthUrl = null;
    try {
      const res = await apiFetch('/api/v1/users/me/identities/link/start', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ redirectAfter: '/profile/settings' }),
      });
      if (!res.ok) {
        const parsed = await parseMultiIdentityApiError(res, 'Failed to start account linking');
        if (parsed.code === 'step_up_required' && typeof parsed.details?.reauthUrl === 'string') {
          this._reauthUrl = parsed.details.reauthUrl;
          this._feedback = {
            variant: 'warning',
            message: 'Recent sign-in required before linking another Google account.',
          };
          return;
        }
        this._feedback = { variant: 'danger', message: parsed.message };
        return;
      }
      const data = (await res.json()) as LinkStartResponse;
      if (data.authorizeUrl) {
        this.navigateToUrl(data.authorizeUrl);
      }
    } catch {
      this._feedback = { variant: 'danger', message: 'Failed to start account linking' };
    } finally {
      this._actionBusy = false;
    }
  }

  private async _handleMergeStart(): Promise<void> {
    this._actionBusy = true;
    this._feedback = null;
    this._reauthUrl = null;
    try {
      const res = await apiFetch('/api/v1/users/me/merge/start', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ redirectAfter: '/profile/settings' }),
      });
      if (!res.ok) {
        const parsed = await parseMultiIdentityApiError(res, 'Failed to start account merge');
        if (parsed.code === 'self_service_merge_disabled') {
          this._allowSelfServiceMerge = false;
          this._feedback = {
            variant: 'warning',
            message: multiIdentityCallbackErrorMessage('self_service_merge_disabled'),
          };
          return;
        }
        if (parsed.code === 'step_up_required' && typeof parsed.details?.reauthUrl === 'string') {
          this._reauthUrl = parsed.details.reauthUrl;
          this._feedback = {
            variant: 'warning',
            message: 'Recent sign-in required before merging another account.',
          };
          return;
        }
        this._feedback = { variant: 'danger', message: parsed.message };
        return;
      }
      const data = (await res.json()) as LinkStartResponse;
      if (data.authorizeUrl) {
        this.navigateToUrl(data.authorizeUrl);
      }
    } catch {
      this._feedback = { variant: 'danger', message: 'Failed to start account merge' };
    } finally {
      this._actionBusy = false;
    }
  }

  private async _handleSetPrimary(identity: LinkedIdentityView): Promise<void> {
    this._actionBusy = true;
    this._feedback = null;
    this._reauthUrl = null;
    try {
      const res = await apiFetch(
        `/api/v1/users/me/identities/${encodeURIComponent(identity.id)}/primary`,
        { method: 'PUT' }
      );
      if (!res.ok) {
        const parsed = await parseMultiIdentityApiError(res, 'Failed to update primary identity');
        this._feedback = { variant: 'danger', message: parsed.message };
        return;
      }
      this._feedback = {
        variant: 'success',
        message: `${identity.email} is now your primary identity.`,
      };
      await this.loadIdentities();
      this.dispatchEvent(
        new CustomEvent('linked-identities-changed', { bubbles: true, composed: true })
      );
    } catch {
      this._feedback = { variant: 'danger', message: 'Failed to update primary identity' };
    } finally {
      this._actionBusy = false;
    }
  }

  private _openUnlinkDialog(identity: LinkedIdentityView): void {
    this._unlinkTarget = identity;
    this._unlinkError = null;
    this._unlinkSubmitting = false;
    if (identity.isPrimary) {
      const replacement = this._identities.find((id) => id.id !== identity.id && id.emailVerified);
      this._unlinkNewPrimaryId = replacement?.id ?? '';
    } else {
      this._unlinkNewPrimaryId = '';
    }
  }

  private _closeUnlinkDialog(): void {
    if (this._unlinkSubmitting) return;
    this._unlinkTarget = null;
    this._unlinkNewPrimaryId = '';
    this._unlinkError = null;
  }

  private async _confirmUnlink(): Promise<void> {
    const target = this._unlinkTarget;
    if (!target) return;
    if (target.isPrimary && !this._unlinkNewPrimaryId) {
      this._unlinkError = 'Select a replacement primary identity before unlinking.';
      return;
    }
    this._unlinkSubmitting = true;
    this._unlinkError = null;
    this._reauthUrl = null;
    try {
      const body =
        target.isPrimary && this._unlinkNewPrimaryId
          ? JSON.stringify({ newPrimaryIdentityId: this._unlinkNewPrimaryId })
          : undefined;
      const res = await apiFetch(
        `/api/v1/users/me/identities/${encodeURIComponent(target.id)}`,
        body
          ? { method: 'DELETE', headers: { 'Content-Type': 'application/json' }, body }
          : { method: 'DELETE' }
      );
      if (!res.ok) {
        const parsed = await parseMultiIdentityApiError(res, 'Failed to unlink identity');
        if (parsed.code === 'step_up_required' && typeof parsed.details?.reauthUrl === 'string') {
          this._reauthUrl = parsed.details.reauthUrl;
          this._unlinkTarget = null;
          this._feedback = {
            variant: 'warning',
            message: 'Recent sign-in required before unlinking an identity.',
          };
          return;
        }
        this._unlinkError = parsed.message;
        return;
      }
      const data = (await res.json()) as UnlinkResponse;
      this._unlinkTarget = null;
      this._unlinkNewPrimaryId = '';
      this._feedback = {
        variant: data.currentSessionInvalidated ? 'warning' : 'success',
        message: data.currentSessionInvalidated
          ? `Unlinked ${target.email}. Your current session used this identity and has been signed out.`
          : `Unlinked ${target.email} from your profile.`,
      };
      await this.loadIdentities();
      this.dispatchEvent(
        new CustomEvent('linked-identities-changed', { bubbles: true, composed: true })
      );
    } catch {
      this._unlinkError = 'Failed to unlink identity';
    } finally {
      this._unlinkSubmitting = false;
    }
  }

  private async _loadSelfServiceMergePreview(ticketId: string): Promise<void> {
    this._mergeTicketId = ticketId;
    this._mergePreview = null;
    this._mergePreviewLoading = true;
    this._mergePreviewError = null;
    this._mergeCommitError = null;
    this._mergeResolutions = {};
    try {
      const res = await apiFetch('/api/v1/users/me/merge/preview', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ ticketId }),
      });
      if (!res.ok) {
        const parsed = await parseMultiIdentityApiError(res, 'Failed to load merge preview');
        if (this._mergeTicketId !== ticketId) return;
        if (parsed.code === 'self_service_merge_disabled') {
          this._allowSelfServiceMerge = false;
        }
        this._mergePreviewError = parsed.message;
        return;
      }
      const preview = (await res.json()) as MergePreviewResponse;
      if (this._mergeTicketId !== ticketId) return;
      this._mergePreview = preview;
      const defaults: Record<string, string> = {};
      for (const c of preview.keyConflicts ?? []) {
        const k = mergeConflictKey(c);
        defaults[k] = preview.resolutionDefaults?.[k] || c.defaultResolution || 'keep_target';
      }
      this._mergeResolutions = defaults;
    } catch {
      if (this._mergeTicketId !== ticketId) return;
      this._mergePreviewError = 'Failed to load merge preview';
    } finally {
      if (this._mergeTicketId === ticketId) {
        this._mergePreviewLoading = false;
      }
    }
  }

  private _closeMergeDialog(): void {
    if (this._mergeCommitting) return;
    this._mergeTicketId = null;
    this._mergePreview = null;
    this._mergePreviewLoading = false;
    this._mergePreviewError = null;
    this._mergeCommitError = null;
    this._mergeResolutions = {};
  }

  private async _confirmSelfServiceMerge(): Promise<void> {
    if (!this._mergeTicketId || !this._mergePreview) return;
    this._mergeCommitting = true;
    this._mergeCommitError = null;
    try {
      const res = await apiFetch('/api/v1/users/me/merge/commit', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          ticketId: this._mergeTicketId,
          previewHash: this._mergePreview.previewHash,
          conflictResolutions: this._mergeResolutions,
        }),
      });
      if (!res.ok) {
        const parsed = await parseMultiIdentityApiError(res, 'Failed to complete account merge');
        if (parsed.code === 'self_service_merge_disabled') {
          this._allowSelfServiceMerge = false;
        }
        if (parsed.code === 'step_up_required' && typeof parsed.details?.reauthUrl === 'string') {
          this._reauthUrl = parsed.details.reauthUrl;
        }
        this._mergeCommitError = parsed.message;
        return;
      }
      const result = (await res.json()) as MergeCommitResponse;
      const sourceEmail = this._mergePreview.source.email;
      this._mergeTicketId = null;
      this._mergePreview = null;
      this._mergeResolutions = {};
      this._feedback = {
        variant: 'success',
        message: `Merged ${sourceEmail} into your profile (merge ${result.mergeId.slice(0, 8)}).`,
      };
      await this.loadIdentities();
      this.dispatchEvent(
        new CustomEvent('linked-identities-changed', { bubbles: true, composed: true })
      );
    } catch {
      this._mergeCommitError = 'Failed to complete account merge';
    } finally {
      this._mergeCommitting = false;
    }
  }

  private _renderIdentityRow(identity: LinkedIdentityView): TemplateResult {
    const isOnlyIdentity = this._identities.length <= 1;
    const providerIcon = identity.provider === 'google' ? 'google' : 'link-45deg';
    const linkedLabel = identity.createdAt ? formatInstant(identity.createdAt, 'date') : '';
    const lastLoginLabel = identity.lastLoginAt ? formatRelative(identity.lastLoginAt) : 'Never';

    return html`
      <div class="identity-row" data-testid="linked-identity-row" data-identity-id=${identity.id}>
        <div class="identity-main">
          <div class="identity-avatar">
            ${identity.avatarUrl
              ? html`<img
                  src=${identity.avatarUrl}
                  alt=${identity.displayName || identity.email}
                  referrerpolicy="no-referrer"
                />`
              : html`<sl-icon name=${providerIcon}></sl-icon>`}
          </div>
          <div class="identity-info">
            <div class="identity-email-row">
              <span class="identity-email">${identity.email}</span>
              ${identity.isPrimary
                ? html`<sl-badge variant="primary" pill data-testid="primary-badge"
                    >Primary</sl-badge
                  >`
                : nothing}
              ${identity.emailVerified
                ? html`<sl-badge variant="success" pill data-testid="verified-badge"
                    >Verified</sl-badge
                  >`
                : html`<sl-badge variant="warning" pill>Unverified</sl-badge>`}
              ${identity.isCurrentSession
                ? html`<sl-badge variant="neutral" pill data-testid="current-session-badge"
                    >Current session</sl-badge
                  >`
                : nothing}
              ${identity.hostedDomain
                ? html`<sl-badge variant="neutral" pill>${identity.hostedDomain}</sl-badge>`
                : nothing}
            </div>
            <div class="identity-meta">
              <span>Provider: ${identity.provider}</span>
              ${linkedLabel ? html`<span>Linked ${linkedLabel}</span>` : nothing}
              <span>Last sign-in: ${lastLoginLabel}</span>
            </div>
          </div>
        </div>
        <div class="identity-actions">
          ${!identity.isPrimary && identity.emailVerified
            ? html`
                <sl-button
                  size="small"
                  variant="default"
                  data-testid="set-primary-btn"
                  ?disabled=${this._actionBusy}
                  @click=${(): void => {
                    void this._handleSetPrimary(identity);
                  }}
                >
                  <sl-icon slot="prefix" name="star"></sl-icon>
                  Make Primary
                </sl-button>
              `
            : nothing}
          <sl-button
            size="small"
            variant="danger"
            outline
            data-testid="unlink-identity-btn"
            title=${isOnlyIdentity
              ? 'You must keep at least one linked identity'
              : `Unlink ${identity.email}`}
            ?disabled=${this._actionBusy || isOnlyIdentity}
            @click=${(): void => this._openUnlinkDialog(identity)}
          >
            <sl-icon slot="prefix" name="trash"></sl-icon>
            Unlink
          </sl-button>
        </div>
      </div>
    `;
  }

  private _renderUnlinkDialog(): TemplateResult | typeof nothing {
    const target = this._unlinkTarget;
    if (!target) return nothing;
    const replacements = this._identities.filter((id) => id.id !== target.id && id.emailVerified);

    return html`
      <sl-dialog
        label="Unlink Identity"
        open
        data-testid="unlink-identity-dialog"
        @sl-request-close=${(e: Event): void => {
          if (e.target !== e.currentTarget) return;
          if (this._unlinkSubmitting) {
            e.preventDefault();
            return;
          }
          this._closeUnlinkDialog();
        }}
      >
        <div class="dialog-body">
          <p class="dialog-text">
            Unlinking <strong>${target.email}</strong> immediately signs out any active sessions
            authenticated with that Google account.
          </p>
          ${target.isPrimary
            ? html`
                <sl-select
                  label="Replacement primary identity"
                  data-testid="unlink-replacement-primary-select"
                  .value=${this._unlinkNewPrimaryId}
                  ?disabled=${this._unlinkSubmitting}
                  @sl-change=${(e: Event): void => {
                    this._unlinkNewPrimaryId = (e.target as HTMLElement & { value: string }).value;
                  }}
                >
                  ${replacements.map(
                    (id) => html`<sl-option value=${id.id}>${id.email}</sl-option>`
                  )}
                </sl-select>
              `
            : nothing}
          ${this._unlinkError
            ? html`
                <sl-alert variant="danger" open data-testid="unlink-error">
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this._unlinkError}
                </sl-alert>
              `
            : nothing}
        </div>
        <sl-button
          slot="footer"
          variant="default"
          ?disabled=${this._unlinkSubmitting}
          @click=${(): void => this._closeUnlinkDialog()}
        >
          Cancel
        </sl-button>
        <sl-button
          slot="footer"
          variant="danger"
          data-testid="confirm-unlink-btn"
          ?loading=${this._unlinkSubmitting}
          ?disabled=${this._unlinkSubmitting || (target.isPrimary && !this._unlinkNewPrimaryId)}
          @click=${(): void => {
            void this._confirmUnlink();
          }}
        >
          Unlink
        </sl-button>
      </sl-dialog>
    `;
  }

  private _renderSelfServiceMergeDialog(): TemplateResult | typeof nothing {
    if (!this._mergeTicketId) return nothing;
    const preview = this._mergePreview;
    const runningAgents = preview?.runningAgentIds ?? [];
    const hasRunningAgents = runningAgents.length > 0;
    const counts = preview ? nonZeroMergeCounts(preview.countsByCategory) : [];

    return html`
      <sl-dialog
        label="Review Account Merge"
        open
        style="--width: 40rem;"
        data-testid="self-service-merge-dialog"
        @sl-request-close=${(e: Event): void => {
          if (e.target !== e.currentTarget) return;
          if (this._mergeCommitting) {
            e.preventDefault();
            return;
          }
          this._closeMergeDialog();
        }}
      >
        <div class="dialog-body">
          ${this._mergePreviewLoading
            ? html`
                <div class="loading-row">
                  <sl-spinner></sl-spinner>
                  Loading merge preview…
                </div>
              `
            : this._mergePreviewError
              ? html`
                  <sl-alert variant="danger" open data-testid="merge-preview-error">
                    <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                    ${this._mergePreviewError}
                  </sl-alert>
                `
              : preview
                ? html`
                    <div class="merge-summary-grid">
                      <div class="merge-account-box">
                        <div class="merge-account-label">Account Being Merged (Source)</div>
                        <div class="merge-account-email">${preview.source.email}</div>
                        <div class="merge-account-role">Role: ${preview.source.role}</div>
                      </div>
                      <div class="merge-account-box">
                        <div class="merge-account-label">Surviving Profile (Target)</div>
                        <div class="merge-account-email">${preview.target.email}</div>
                        <div class="merge-account-role">Role: ${preview.target.role}</div>
                      </div>
                    </div>

                    ${hasRunningAgents
                      ? html`
                          <sl-alert
                            variant="danger"
                            open
                            data-testid="merge-running-agents-blocker"
                          >
                            <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                            Stop ${runningAgents.length} running
                            ${runningAgents.length === 1 ? 'agent' : 'agents'} on
                            <strong>${preview.source.email}</strong> before committing this merge.
                          </sl-alert>
                        `
                      : nothing}
                    ${counts.length > 0
                      ? html`
                          <div>
                            <h3 class="section-subheading">Items moving to your profile</h3>
                            <ul class="merge-counts-list">
                              ${counts.map(
                                (item) => html`
                                  <li
                                    class=${item.highlight === 'warning'
                                      ? 'merge-count-warning'
                                      : ''}
                                  >
                                    <span>${item.label}</span>
                                    <strong>${item.count}</strong>
                                  </li>
                                `
                              )}
                            </ul>
                          </div>
                        `
                      : html`<p class="dialog-text">
                          No owned items to transfer besides linked identities.
                        </p>`}
                    ${preview.singleRowConflicts && preview.singleRowConflicts.length > 0
                      ? html`
                          <sl-alert variant="warning" open>
                            <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                            <ul class="warning-list">
                              ${preview.singleRowConflicts.map(
                                (c) => html`<li><strong>${c.table}:</strong> ${c.warning}</li>`
                              )}
                            </ul>
                          </sl-alert>
                        `
                      : nothing}
                    ${preview.keyConflicts && preview.keyConflicts.length > 0
                      ? html`
                          <div>
                            <h3 class="section-subheading">Name collisions</h3>
                            <div class="conflict-list">
                              ${preview.keyConflicts.map((c) => {
                                const k = mergeConflictKey(c);
                                const val =
                                  this._mergeResolutions[k] || c.defaultResolution || 'keep_target';
                                return html`
                                  <div class="conflict-item">
                                    <span class="conflict-title"
                                      >${c.category}: <code>${c.key}</code></span
                                    >
                                    <sl-select
                                      size="small"
                                      label="Resolution for ${c.category} ${c.key}"
                                      .value=${val}
                                      ?disabled=${this._mergeCommitting}
                                      @sl-change=${(e: Event): void => {
                                        const next = (e.target as HTMLElement & { value: string })
                                          .value;
                                        this._mergeResolutions = {
                                          ...this._mergeResolutions,
                                          [k]: next,
                                        };
                                      }}
                                    >
                                      <sl-option value="keep_target"
                                        >Keep current profile's item (drop source)</sl-option
                                      >
                                      <sl-option value="rename_source"
                                        >Keep both (rename merged item)</sl-option
                                      >
                                    </sl-select>
                                  </div>
                                `;
                              })}
                            </div>
                          </div>
                        `
                      : nothing}
                    ${this._mergeCommitError
                      ? html`
                          <sl-alert variant="danger" open data-testid="merge-commit-error">
                            <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                            ${this._mergeCommitError}
                          </sl-alert>
                        `
                      : nothing}
                  `
                : nothing}
        </div>
        <sl-button
          slot="footer"
          variant="default"
          ?disabled=${this._mergeCommitting}
          @click=${(): void => this._closeMergeDialog()}
        >
          Cancel
        </sl-button>
        ${preview
          ? html`
              <sl-button
                slot="footer"
                variant="primary"
                data-testid="confirm-self-service-merge-btn"
                ?loading=${this._mergeCommitting}
                ?disabled=${this._mergeCommitting || hasRunningAgents}
                @click=${(): void => {
                  void this._confirmSelfServiceMerge();
                }}
              >
                Confirm Merge
              </sl-button>
            `
          : nothing}
      </sl-dialog>
    `;
  }

  override render(): TemplateResult {
    return html`
      <div class="settings-card" data-testid="linked-identities-card">
        <h2 class="section-title">
          <sl-icon name="link-45deg"></sl-icon>
          Linked Identities
        </h2>
        <p class="section-description">
          Sign in to this Scion profile with any of your linked Google accounts. Your primary
          identity is used for messaging, mentions, and notifications.
        </p>

        ${this._feedback
          ? html`
              <sl-alert
                class="feedback-banner"
                variant=${this._feedback.variant}
                open
                closable
                data-testid="linked-identities-feedback"
                @sl-after-hide=${(e: Event): void => {
                  if (e.target !== e.currentTarget) return;
                  this._feedback = null;
                  this._reauthUrl = null;
                }}
              >
                <sl-icon
                  slot="icon"
                  name=${this._feedback.variant === 'success'
                    ? 'check-circle'
                    : 'exclamation-triangle'}
                ></sl-icon>
                ${this._feedback.message}
                ${this._reauthUrl
                  ? html`
                      <div class="feedback-cta">
                        <sl-button
                          size="small"
                          variant="primary"
                          data-testid="step-up-reauth-btn"
                          @click=${(): void => {
                            if (this._reauthUrl) this.navigateToUrl(this._reauthUrl);
                          }}
                        >
                          Re-authenticate with Google
                        </sl-button>
                      </div>
                    `
                  : nothing}
                ${this._feedback.showMergeCta && this._allowSelfServiceMerge
                  ? html`
                      <div class="feedback-cta">
                        <sl-button
                          size="small"
                          variant="primary"
                          data-testid="inline-merge-cta-btn"
                          ?disabled=${this._actionBusy}
                          @click=${(): void => {
                            void this._handleMergeStart();
                          }}
                        >
                          <sl-icon slot="prefix" name="arrow-left-right"></sl-icon>
                          Merge Another Account
                        </sl-button>
                      </div>
                    `
                  : nothing}
              </sl-alert>
            `
          : nothing}

        <div class="card-actions">
          <sl-button
            size="small"
            variant="primary"
            data-testid="link-google-btn"
            ?loading=${this._actionBusy}
            ?disabled=${this._actionBusy}
            @click=${(): void => {
              void this._handleLinkStart();
            }}
          >
            <sl-icon slot="prefix" name="google"></sl-icon>
            Link Google Account
          </sl-button>
          ${this._allowSelfServiceMerge
            ? html`
                <sl-button
                  size="small"
                  variant="default"
                  data-testid="merge-another-account-btn"
                  ?disabled=${this._actionBusy}
                  @click=${(): void => {
                    void this._handleMergeStart();
                  }}
                >
                  <sl-icon slot="prefix" name="arrow-left-right"></sl-icon>
                  Merge Another Account
                </sl-button>
              `
            : nothing}
        </div>

        ${this._loading
          ? html`
              <div class="loading-row">
                <sl-spinner></sl-spinner>
                Loading linked identities…
              </div>
            `
          : this._loadError
            ? html`
                <sl-alert variant="danger" open data-testid="linked-identities-load-error">
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this._loadError}
                </sl-alert>
              `
            : this._identities.length === 0
              ? html`
                  <div class="empty-identities">
                    No external Google identities are linked yet. Sign in with Google or link an
                    account above.
                  </div>
                `
              : html`
                  <div class="identity-list">
                    ${this._identities.map((id) => this._renderIdentityRow(id))}
                  </div>
                `}
      </div>

      ${this._renderUnlinkDialog()} ${this._renderSelfServiceMergeDialog()}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-linked-identities-card': ScionLinkedIdentitiesCard;
  }
}
