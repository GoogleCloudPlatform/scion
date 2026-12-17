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
 * <scion-review-submit-dialog>: Pre-submit "Share / Notify" summary dialog
 * shown when submitting a review whose new/changed comments contain @mentions
 * (ptone/scion#5114).
 *
 * Shows:
 * - Mentioned recipients who have read access and will be notified.
 * - Mentioned recipients who lack read access, with explicit unchecked-by-default
 *   grant-at-submit controls for same-project targets when the caller holds
 *   canManage/canShare (`canGrant: true`).
 * - Any unresolved mention handles.
 * - A "Send without notifying" toggle (suppresses mention notifications only;
 *   the artifact owner still receives the review summary).
 */

import { LitElement, css, html, nothing } from 'lit';
import type { TemplateResult } from 'lit';
import { customElement, query, state } from 'lit/decorators.js';
import type SlDialog from '@shoelace-style/shoelace/dist/components/dialog/dialog.js';
import type SlCheckbox from '@shoelace-style/shoelace/dist/components/checkbox/checkbox.js';
import type SlSelect from '@shoelace-style/shoelace/dist/components/select/select.js';

import type {
  FinalizeGrant,
  MentionsCheckRecipient,
  MentionsCheckResponse,
} from '../../client/artifacts.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from './dialog-keyboard.js';

export interface ReviewSubmitDialogResult {
  grants: FinalizeGrant[];
  suppressMentionNotifications: boolean;
}

export interface HTMLSubmitPreviewItem {
  id: string;
  targetLabel: string;
  body: string;
  isReply: boolean;
  startedSeq?: number | undefined;
  viewedSeq?: number | undefined;
  earlierWarning?: string | undefined;
}

export interface HTMLSubmitPreviewOptions {
  viewedSeq: number;
  currentSeq?: number | undefined;
  groupIndex?: number | undefined;
  groupTotal?: number | undefined;
  ownerLabel: string;
  items: HTMLSubmitPreviewItem[];
  totalPendingCount?: number | undefined;
  mentionCheck?: MentionsCheckResponse | null | undefined;
  mentionCheckError?: string | undefined;
  mentionsTruncatedLocally?: boolean | undefined;
  onRetryMentionCheck?:
    | (() => Promise<{
        mentionCheck: MentionsCheckResponse | null;
        mentionCheckError?: string | undefined;
      }>)
    | undefined;
}

@customElement('scion-review-submit-dialog')
export class ScionReviewSubmitDialog extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);

  @state() private open = false;
  @state() private check: MentionsCheckResponse | null = null;
  @state() private htmlPreview: HTMLSubmitPreviewOptions | null = null;
  @state() private retryingMentionCheck = false;
  @state() private selectedGrants: Record<string, 'read' | 'review'> = {};
  @state() private grantPermissions: Record<string, 'read' | 'review'> = {};
  @state() private suppressMentionNotifications = false;

  @query('sl-dialog') private dialogEl?: SlDialog;

  private pendingResolve: ((result: ReviewSubmitDialogResult | null) => void) | null = null;
  private pendingHTMLResolve: ((confirmed: boolean) => void) | null = null;

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    if (this.pendingResolve) {
      this.finish(null);
    }
  }

  static override styles = [
    keyboardSafeDialogStyles,
    css`
      sl-dialog::part(panel) {
        width: min(34rem, calc(100vw - 1.5rem));
      }

      .section {
        margin-bottom: 1rem;
      }

      .section:last-of-type {
        margin-bottom: 0;
      }

      .section-title {
        display: flex;
        align-items: center;
        gap: 0.4rem;
        font-size: 0.8125rem;
        font-weight: 600;
        color: var(--scion-text);
        margin: 0 0 0.5rem 0;
      }

      .recipient-list {
        list-style: none;
        margin: 0;
        padding: 0;
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
      }

      .recipient-row {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.75rem;
        padding: 0.5rem 0.65rem;
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        background: var(--scion-surface);
      }

      .recipient-info {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        min-width: 0;
        flex: 1;
      }

      .recipient-icon {
        color: var(--scion-text-muted);
        flex-shrink: 0;
      }

      .recipient-text {
        min-width: 0;
        display: flex;
        flex-direction: column;
        gap: 0.1rem;
      }

      .recipient-name-line {
        display: flex;
        align-items: center;
        gap: 0.4rem;
        flex-wrap: wrap;
        font-size: 0.875rem;
        color: var(--scion-text);
      }

      .recipient-handle {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }

      .recipient-note {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }

      .grant-controls {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        flex-shrink: 0;
      }

      .grant-select {
        width: 6.5rem;
      }

      .grant-select::part(form-control-label) {
        position: absolute;
        width: 1px;
        height: 1px;
        padding: 0;
        margin: -1px;
        overflow: hidden;
        clip: rect(0, 0, 0, 0);
        white-space: nowrap;
        border: 0;
      }

      .muted-note {
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
        margin: 0.5rem 0 0 0;
      }

      .opt-out-box {
        margin-top: 1rem;
        padding-top: 0.85rem;
        border-top: 1px solid var(--scion-border);
      }

      .opt-out-hint {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
        margin: 0.25rem 0 0 1.65rem;
      }

      .footer-actions {
        display: flex;
        justify-content: flex-end;
        gap: 0.5rem;
      }
    `,
  ];

  /**
   * Opens the pre-submit dialog for `check` and resolves with the reviewer's
   * grant-at-submit selections and notification opt-out, or `null` if cancelled.
   */
  prompt(check: MentionsCheckResponse): Promise<ReviewSubmitDialogResult | null> {
    if (this.pendingResolve) {
      this.pendingResolve(null);
      this.pendingResolve = null;
    }
    this.check = check;
    this.selectedGrants = {};
    const perms: Record<string, 'read' | 'review'> = {};
    for (const r of check.recipients) {
      if (r.status === 'no_access' && r.canGrant) {
        perms[this.recipientKey(r)] = r.defaultGrantPermission ?? 'read';
      }
    }
    this.grantPermissions = perms;
    this.suppressMentionNotifications = false;
    this.open = true;

    return new Promise<ReviewSubmitDialogResult | null>((resolve) => {
      this.pendingResolve = resolve;
    });
  }

  private recipientKey(r: MentionsCheckRecipient): string {
    return `${r.kind}:${r.ref}`;
  }

  /** Opens the dialog in HTML discussion preview mode (hides Markdown-only controls). */
  askHTMLPreview(opts: HTMLSubmitPreviewOptions): Promise<boolean> {
    if (this.pendingResolve || this.pendingHTMLResolve) {
      this.finish(null);
    }
    this.check = null;
    this.htmlPreview = opts;
    this.open = true;
    return new Promise<boolean>((resolve) => {
      this.pendingHTMLResolve = resolve;
    });
  }

  private finish(result: ReviewSubmitDialogResult | null): void {
    const resolve = this.pendingResolve;
    const resolveHTML = this.pendingHTMLResolve;
    this.pendingResolve = null;
    this.pendingHTMLResolve = null;
    this.open = false;
    if (resolve) resolve(result);
    if (resolveHTML) resolveHTML(result !== null);
  }

  private onDialogHide(e: Event): void {
    if (e.composedPath()[0] !== this.dialogEl) return;
    if (this.pendingResolve || this.pendingHTMLResolve) {
      this.finish(null);
    }
  }

  private onDialogRequestClose(e: Event): void {
    if (e.composedPath()[0] !== this.dialogEl) return;
    const detail = (e as CustomEvent<{ source: string }>).detail;
    if (detail?.source === 'overlay') {
      e.preventDefault();
    }
  }

  private onToggleGrant(r: MentionsCheckRecipient, e: Event): void {
    const key = this.recipientKey(r);
    const checked = Boolean((e.target as SlCheckbox | null)?.checked);
    const next = { ...this.selectedGrants };
    if (checked) {
      next[key] = this.grantPermissions[key] ?? r.defaultGrantPermission ?? 'read';
    } else {
      delete next[key];
    }
    this.selectedGrants = next;
  }

  private onChangePermission(r: MentionsCheckRecipient, e: Event): void {
    const key = this.recipientKey(r);
    const val = (e.target as SlSelect | null)?.value;
    const perm: 'read' | 'review' = val === 'review' ? 'review' : 'read';
    this.grantPermissions = { ...this.grantPermissions, [key]: perm };
    if (key in this.selectedGrants) {
      this.selectedGrants = { ...this.selectedGrants, [key]: perm };
    }
  }

  private onToggleSuppress(e: Event): void {
    this.suppressMentionNotifications = Boolean((e.target as SlCheckbox | null)?.checked);
  }

  private onConfirm(): void {
    const grants: FinalizeGrant[] = [];
    if (this.check) {
      for (const r of this.check.recipients) {
        const key = this.recipientKey(r);
        if (r.status === 'no_access' && r.canGrant && key in this.selectedGrants) {
          grants.push({
            kind: r.kind,
            ref: r.ref,
            permission: this.selectedGrants[key],
          });
        }
      }
    }
    this.finish({
      grants,
      suppressMentionNotifications: this.suppressMentionNotifications,
    });
  }

  private async handleRetryMentionCheck(): Promise<void> {
    const preview = this.htmlPreview;
    if (!preview?.onRetryMentionCheck || this.retryingMentionCheck) return;
    this.retryingMentionCheck = true;
    try {
      const res = await preview.onRetryMentionCheck();
      if (this.htmlPreview === preview) {
        this.htmlPreview = {
          ...preview,
          mentionCheck: res.mentionCheck,
          mentionCheckError: res.mentionCheckError,
        };
      }
    } finally {
      this.retryingMentionCheck = false;
    }
  }

  private renderWillNotifyRow(r: MentionsCheckRecipient): TemplateResult {
    return html`
      <li class="recipient-row" data-recipient=${this.recipientKey(r)}>
        <div class="recipient-info">
          <sl-icon class="recipient-icon" name=${r.kind === 'agent' ? 'cpu' : 'person'}></sl-icon>
          <div class="recipient-text">
            <div class="recipient-name-line">
              <span>${r.displayName}</span>
              ${r.handle ? html`<span class="recipient-handle">@${r.handle}</span>` : nothing}
              ${r.accountStatus === 'invited'
                ? html`<sl-tag size="small" variant="neutral">Invited</sl-tag>`
                : nothing}
            </div>
          </div>
        </div>
      </li>
    `;
  }

  private renderNoAccessRow(r: MentionsCheckRecipient): TemplateResult {
    const key = this.recipientKey(r);
    const checked = key in this.selectedGrants;
    const perm = this.grantPermissions[key] ?? r.defaultGrantPermission ?? 'read';
    const allowsReview = r.allowedGrantPermissions?.includes('review') ?? false;
    const noGrantReason = this.check?.canGrant
      ? 'Not in this project — use Manage Access to share across projects.'
      : "Won't be notified — no read access.";

    return html`
      <li class="recipient-row" data-recipient=${key}>
        <div class="recipient-info">
          <sl-icon class="recipient-icon" name=${r.kind === 'agent' ? 'cpu' : 'person'}></sl-icon>
          <div class="recipient-text">
            <div class="recipient-name-line">
              <span>${r.displayName}</span>
              ${r.handle ? html`<span class="recipient-handle">@${r.handle}</span>` : nothing}
              ${r.accountStatus === 'invited'
                ? html`<sl-tag size="small" variant="neutral">Invited</sl-tag>`
                : nothing}
            </div>
            ${!r.canGrant ? html`<span class="recipient-note">${noGrantReason}</span>` : nothing}
          </div>
        </div>
        ${r.canGrant
          ? html`
              <div class="grant-controls">
                <sl-checkbox
                  size="small"
                  ?checked=${checked}
                  @sl-change=${(e: Event) => this.onToggleGrant(r, e)}
                >
                  Grant access
                </sl-checkbox>
                ${allowsReview
                  ? html`
                      <sl-select
                        class="grant-select"
                        size="small"
                        label="Grant permission"
                        .value=${perm}
                        ?disabled=${!checked}
                        @sl-change=${(e: Event) => this.onChangePermission(r, e)}
                      >
                        <sl-option value="read">View</sl-option>
                        <sl-option value="review">Review</sl-option>
                      </sl-select>
                    `
                  : html`<sl-tag size="small" variant="neutral">View</sl-tag>`}
              </div>
            `
          : nothing}
      </li>
    `;
  }

  override render(): TemplateResult {
    if (this.htmlPreview) {
      const p = this.htmlPreview;
      const groupSuffix =
        p.groupTotal && p.groupTotal > 1 && p.groupIndex
          ? ` · Group ${p.groupIndex} of ${p.groupTotal}`
          : '';
      const mc = p.mentionCheck ?? null;
      const recipients = mc?.recipients ?? [];
      const eligibleMentions = recipients.filter(
        (r) =>
          r.status === 'will_notify' &&
          r.canRead &&
          (!r.accountStatus || r.accountStatus === 'active')
      );
      const blockedMentions = recipients.filter(
        (r) =>
          r.status !== 'will_notify' ||
          !r.canRead ||
          (Boolean(r.accountStatus) && r.accountStatus !== 'active')
      );
      const unresolved = mc?.unresolved ?? [];
      const truncated = Boolean(mc?.truncated || p.mentionsTruncatedLocally);
      const needsRepair =
        Boolean(p.mentionCheckError) ||
        blockedMentions.length > 0 ||
        unresolved.length > 0 ||
        truncated;
      const hasMorePending =
        typeof p.totalPendingCount === 'number' && p.totalPendingCount > p.items.length;
      return html`
        <sl-dialog
          label="Submit HTML review comments"
          ?open=${this.open}
          @sl-hide=${this.onDialogHide}
          @sl-request-close=${this.onDialogRequestClose}
        >
          <div class="section">
            <h3 class="section-title">
              <sl-icon name="chat-left-text"></sl-icon>
              Posting on v${p.viewedSeq}
              (${hasMorePending
                ? `${p.items.length} of ${p.totalPendingCount} pending items`
                : `${p.items.length} ${p.items.length === 1 ? 'item' : 'items'}`}${groupSuffix})
            </h3>
            ${hasMorePending
              ? html`<p class="muted-note" data-html-submit-batch-note>
                  Submitting the first ${p.items.length} of ${p.totalPendingCount} pending items.
                  The remaining ${(p.totalPendingCount ?? p.items.length) - p.items.length} will
                  stay pending for your next submit.
                </p>`
              : nothing}
            <ul class="recipient-list">
              ${p.items.map(
                (it) => html`
                  <li class="recipient-row">
                    <div class="recipient-text">
                      <div class="recipient-name-line">
                        <strong>${it.isReply ? 'Reply' : it.targetLabel}</strong>
                        ${it.earlierWarning
                          ? html`<sl-badge variant="warning" pill>${it.earlierWarning}</sl-badge>`
                          : nothing}
                      </div>
                      <div class="recipient-note">${it.body}</div>
                    </div>
                  </li>
                `
              )}
            </ul>
            <p class="muted-note">
              Visible to everyone with read access to this artifact. ${p.ownerLabel} will be
              notified. No new artifact version will be published.
            </p>
          </div>

          ${eligibleMentions.length > 0
            ? html`
                <div class="section" data-html-mentions-eligible>
                  <h3 class="section-title">
                    <sl-icon name="bell"></sl-icon>
                    Mentioned recipients who will be notified (${eligibleMentions.length})
                  </h3>
                  <ul class="recipient-list">
                    ${eligibleMentions.map((r) => this.renderWillNotifyRow(r))}
                  </ul>
                </div>
              `
            : nothing}
          ${blockedMentions.length > 0
            ? html`
                <div class="section" data-html-mentions-blocked>
                  <h3 class="section-title">
                    <sl-icon name="lock"></sl-icon>
                    Mentions requiring repair (${blockedMentions.length})
                  </h3>
                  <ul class="recipient-list">
                    ${blockedMentions.map(
                      (r) => html`
                        <li class="recipient-row" data-recipient=${this.recipientKey(r)}>
                          <div class="recipient-info">
                            <sl-icon
                              class="recipient-icon"
                              name=${r.kind === 'agent' ? 'cpu' : 'person'}
                            ></sl-icon>
                            <div class="recipient-text">
                              <div class="recipient-name-line">
                                <span>${r.displayName}</span>
                              </div>
                              <span class="recipient-note">
                                ${r.accountStatus && r.accountStatus !== 'active'
                                  ? 'Account is not active — edit the comment to remove this mention before submitting.'
                                  : 'No read access — HTML reviews do not grant access. Edit the comment to remove this mention.'}
                              </span>
                            </div>
                          </div>
                        </li>
                      `
                    )}
                  </ul>
                </div>
              `
            : nothing}
          ${unresolved.length > 0
            ? html`
                <p class="muted-note" role="alert" data-html-mentions-unresolved>
                  Unresolved mentions must be edited or removed before submitting:
                  ${unresolved.join(', ')}
                </p>
              `
            : nothing}
          ${truncated
            ? html`
                <p class="muted-note" role="alert" data-html-mentions-truncated>
                  At most 10 distinct mentioned recipients are allowed per submit. Remove extra
                  mentions before submitting.
                </p>
              `
            : nothing}
          ${p.mentionCheckError
            ? html`
                <div class="muted-note" role="alert" data-html-mentions-error>
                  <span>${p.mentionCheckError}</span>
                  ${p.onRetryMentionCheck
                    ? html`
                        <sl-button
                          size="small"
                          variant="default"
                          data-html-mentions-retry
                          ?loading=${this.retryingMentionCheck}
                          ?disabled=${this.retryingMentionCheck}
                          @click=${() => void this.handleRetryMentionCheck()}
                        >
                          Retry check
                        </sl-button>
                      `
                    : nothing}
                </div>
              `
            : nothing}

          <div slot="footer" class="footer-actions">
            <sl-button variant="default" @click=${() => this.finish(null)}>Cancel</sl-button>
            <sl-button
              variant="primary"
              ?disabled=${needsRepair}
              @click=${() => this.finish({ grants: [], suppressMentionNotifications: false })}
            >
              Submit ${p.items.length}
            </sl-button>
          </div>
        </sl-dialog>
      `;
    }

    const recipients = this.check?.recipients ?? [];
    const willNotify = recipients.filter((r) => r.status === 'will_notify');
    const noAccess = recipients.filter((r) => r.status === 'no_access');
    const unresolved = this.check?.unresolved ?? [];

    return html`
      <sl-dialog
        label="Share &amp; notify on submit"
        ?open=${this.open}
        @sl-hide=${this.onDialogHide}
        @sl-request-close=${this.onDialogRequestClose}
      >
        ${willNotify.length > 0
          ? html`
              <div class="section">
                <h3 class="section-title">
                  <sl-icon name="bell"></sl-icon>
                  Will be notified (${willNotify.length})
                </h3>
                <ul class="recipient-list">
                  ${willNotify.map((r) => this.renderWillNotifyRow(r))}
                </ul>
              </div>
            `
          : nothing}
        ${noAccess.length > 0
          ? html`
              <div class="section">
                <h3 class="section-title">
                  <sl-icon name="lock"></sl-icon>
                  Won't be notified — no read access (${noAccess.length})
                </h3>
                <ul class="recipient-list">
                  ${noAccess.map((r) => this.renderNoAccessRow(r))}
                </ul>
              </div>
            `
          : nothing}
        ${unresolved.length > 0
          ? html`
              <p class="muted-note">
                <sl-icon name="info-circle"></sl-icon>
                Unresolved mentions (won't be notified):
                ${unresolved.map((h) => `@${h}`).join(', ')}
              </p>
            `
          : nothing}
        ${this.check?.truncated
          ? html`
              <p class="muted-note">
                Showing the first 10 mentioned recipients. Additional mentions will not be notified.
              </p>
            `
          : nothing}

        <div class="opt-out-box">
          <sl-checkbox
            ?checked=${this.suppressMentionNotifications}
            @sl-change=${this.onToggleSuppress}
          >
            Send without notifying
          </sl-checkbox>
          <p class="opt-out-hint">
            Suppresses mention notifications only. The artifact owner still receives the review
            summary.
          </p>
        </div>

        <div slot="footer" class="footer-actions">
          <sl-button variant="default" @click=${() => this.finish(null)}>Cancel</sl-button>
          <sl-button variant="primary" @click=${() => this.onConfirm()}>
            ${this.suppressMentionNotifications ? 'Submit without notifying' : 'Submit review'}
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-review-submit-dialog': ScionReviewSubmitDialog;
  }
}
