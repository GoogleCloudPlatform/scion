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
 * Bulk cleanup dialog for inactive conversations (`hub.conversation_lifecycle`,
 * design §3.7, ptone/scion#9855).
 *
 * Supports two modes:
 * - `direct`: cleans up inactive DMs (default: agents only; optional checkbox
 *   "Include DMs with people" sets `peerKind: 'any'`).
 * - `group`: cleans up inactive threads in a specific project (`projectId`).
 *
 * Flow:
 * 1. Configure inactivity days (default 90, validated 1..36500), action
 *    (Archive | Delete), and (in direct mode) "Include DMs with people".
 * 2. Click **Preview** to call `POST /api/v1/conversations/bulk` with
 *    `dryRun: true` and display matching items, counts, and explained skips.
 * 3. Click **Confirm** to execute with the preview's resolved `inactiveBefore`,
 *    paging while `truncated`, and display per-status results.
 *
 * Events:
 * - `bulk-cleanup-close`: user closed or dismissed the dialog.
 * - `bulk-cleanup-deleting`: `{ keys: string[] }` fired before bulk delete starts.
 * - `bulk-cleanup-delete-settled`: `{ keys: string[] }` fired after bulk delete settles.
 * - `bulk-cleanup-completed`: `{ action, mode, projectId, items }` fired when
 *   execution completes with at least one processed item.
 */

import { LitElement, html, css, nothing } from 'lit';
import type { PropertyValues } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../dialog-keyboard.js';
import {
  BULK_DEFAULT_INACTIVE_DAYS,
  BULK_DEFAULT_LIMIT,
  BULK_MAX_INACTIVE_DAYS,
  BULK_MIN_INACTIVE_DAYS,
  bulkConversationLifecycle,
  countBulkStatuses,
  executeBulkConversationLifecycle,
  explainBulkReason,
  validateInactiveDays,
  type BulkExecutionResult,
  type BulkLifecycleAction,
  type BulkLifecycleItem,
  type BulkLifecycleKind,
  type BulkLifecyclePeerKind,
  type BulkLifecycleResponse,
} from '../../../client/chat-conversation-lifecycle.js';
import { DisplayZoneController } from '../../../utils/display-zone-controller.js';
import { formatInstantWithZone } from '../../../utils/time.js';

export interface BulkCleanupDeletingDetail {
  keys: string[];
}

export interface BulkCleanupCompletedDetail {
  action: BulkLifecycleAction;
  mode: BulkLifecycleKind;
  projectId: string;
  items: BulkLifecycleItem[];
}

type StoredPreviewParams =
  | {
      action: BulkLifecycleAction;
      mode: 'direct';
      projectId: '';
      peerKind: BulkLifecyclePeerKind;
      limit: number;
    }
  | {
      action: BulkLifecycleAction;
      mode: 'group';
      projectId: string;
      limit: number;
    };

interface StoredPreview {
  response: BulkLifecycleResponse;
  params: StoredPreviewParams;
}

@customElement('scion-chat-bulk-cleanup-dialog')
export class ScionChatBulkCleanupDialog extends LitElement {
  @property({ type: Boolean })
  open = false;

  /** `'direct'` for DMs, `'group'` for a project's threads. */
  @property({ type: String })
  mode: BulkLifecycleKind = 'direct';

  /** Required when `mode === 'group'`. */
  @property({ type: String })
  projectId = '';

  /** Human-readable project name for `mode === 'group'`. */
  @property({ type: String })
  projectName = '';

  /**
   * Optional per-request page limit override (defaults to `BULK_DEFAULT_LIMIT`
   * = 100). Exposed as a property so component tests and browser QA can verify
   * multi-page execution without seeding 101+ rows.
   */
  @property({ type: Number })
  pageLimit = BULK_DEFAULT_LIMIT;

  /**
   * Optional pre/post-page hook owned by the parent rail (which stays mounted
   * even if the dialog disconnects mid-run when the experiment flag flips off).
   */
  @property({ attribute: false })
  onBulkDeleteKeys?: (op: 'add' | 'remove', keys: string[]) => void;

  @state() private inactiveDaysInput = String(BULK_DEFAULT_INACTIVE_DAYS);
  @state() private action: BulkLifecycleAction = 'archive';
  @state() private includePeople = false;
  @state() private previewing = false;
  @state() private executing = false;
  @state() private batchNumber = 0;
  @state() private error = '';
  @state() private previewState: StoredPreview | null = null;
  @state() private result: BulkExecutionResult | null = null;

  /**
   * Monotonic counter bumped on open/close/scope/field changes and on every new
   * preview request so out-of-order stale preview responses are dropped (R1).
   */
  private _previewGeneration = 0;
  private _activeDeleteKeys = new Set<string>();

  readonly _zone = new DisplayZoneController(this);
  readonly _dialogKeyboard = new DialogKeyboardController(this);

  static override styles = css`
    ${keyboardSafeDialogStyles}

    sl-dialog::part(panel) {
      width: min(40rem, calc(100vw - 2rem));
      max-width: 100%;
    }

    sl-dialog::part(body) {
      display: flex;
      flex-direction: column;
      gap: 0.875rem;
    }

    .subtitle {
      margin: 0;
      font-size: var(--sl-font-size-small, 0.875rem);
      color: var(--scion-text-muted);
    }

    .form-grid {
      display: flex;
      flex-direction: column;
      gap: 0.875rem;
    }

    .days-row {
      display: flex;
      align-items: flex-end;
      gap: 0.75rem;
      flex-wrap: wrap;
    }

    .days-input {
      flex: 1 1 12rem;
      min-width: 10rem;
    }

    .preview-btn {
      flex: 0 0 auto;
    }

    .include-people-block {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .field-help {
      margin: 0;
      font-size: var(--sl-font-size-x-small, 0.75rem);
      color: var(--scion-text-muted);
    }

    .validation-error,
    .api-error {
      color: var(--scion-danger-600);
      font-size: var(--sl-font-size-small, 0.875rem);
      margin: 0;
    }

    .section-box {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-bg-subtle);
      display: flex;
      flex-direction: column;
      overflow: hidden;
    }

    .section-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      padding: 0.625rem 0.75rem;
      border-bottom: 1px solid var(--scion-border);
      background: var(--scion-surface);
      flex-wrap: wrap;
    }

    .summary-counts {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
      font-size: var(--sl-font-size-small, 0.875rem);
      font-weight: 600;
      color: var(--scion-text);
    }

    .cutoff-note {
      font-size: var(--sl-font-size-x-small, 0.75rem);
      color: var(--scion-text-muted);
    }

    .truncated-note {
      margin: 0;
      padding: 0.5rem 0.75rem;
      font-size: var(--sl-font-size-x-small, 0.75rem);
      color: var(--scion-text-muted);
      border-bottom: 1px solid var(--scion-border);
      background: var(--scion-surface);
    }

    .empty-state {
      padding: 1.25rem 0.75rem;
      text-align: center;
      font-size: var(--sl-font-size-small, 0.875rem);
      color: var(--scion-text-muted);
    }

    .items-scroll {
      max-height: 16rem;
      overflow-y: auto;
    }

    .items-table {
      width: 100%;
      border-collapse: collapse;
      font-size: var(--sl-font-size-x-small, 0.75rem);
    }

    .items-table th {
      position: sticky;
      top: 0;
      text-align: left;
      padding: 0.375rem 0.625rem;
      font-weight: 600;
      color: var(--scion-text-muted);
      background: var(--scion-surface);
      border-bottom: 1px solid var(--scion-border);
      white-space: nowrap;
    }

    .items-table td {
      padding: 0.4375rem 0.625rem;
      border-bottom: 1px solid var(--scion-border-subtle);
      color: var(--scion-text);
      vertical-align: top;
    }

    .items-table tr:last-child td {
      border-bottom: none;
    }

    .conv-cell {
      display: flex;
      flex-direction: column;
      gap: 0.125rem;
      min-width: 0;
    }

    .conv-name-row {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      font-weight: 500;
    }

    .conv-kind {
      color: var(--scion-text-muted);
      white-space: nowrap;
    }

    .status-cell {
      display: flex;
      flex-direction: column;
      gap: 0.1875rem;
      align-items: flex-start;
    }

    .reason-text {
      color: var(--scion-text-muted);
      font-size: var(--sl-font-size-x-small, 0.75rem);
      line-height: 1.3;
    }

    .archived-pill {
      display: inline-block;
      padding: 0.0625rem 0.375rem;
      border-radius: var(--scion-radius-sm);
      background: var(--scion-border-subtle);
      color: var(--scion-text-muted);
      font-size: 0.6875rem;
      font-weight: 500;
    }

    .delete-warning {
      display: flex;
      align-items: flex-start;
      gap: 0.5rem;
      padding: 0.625rem 0.75rem;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-warning-200);
      background: var(--scion-warning-50);
      color: var(--scion-warning-800);
      font-size: var(--sl-font-size-small, 0.875rem);
      line-height: 1.4;
    }

    .delete-warning sl-icon {
      flex: 0 0 auto;
      margin-top: 0.125rem;
    }

    .progress-note {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      font-size: var(--sl-font-size-small, 0.875rem);
      color: var(--scion-text-muted);
    }

    .footer-actions {
      display: flex;
      align-items: center;
      justify-content: flex-end;
      gap: 0.5rem;
      width: 100%;
    }
  `;

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this._previewGeneration++;
    if (this._activeDeleteKeys.size > 0) {
      this.removeActiveDeleteKeys([...this._activeDeleteKeys]);
    }
  }

  protected override willUpdate(changed: PropertyValues<this>): void {
    if (changed.has('open')) {
      this._previewGeneration++;
      if (this.open) {
        this.resetState();
      } else {
        this.previewing = false;
        this.previewState = null;
        this.result = null;
        this.error = '';
      }
    } else if (this.open && (changed.has('mode') || changed.has('projectId'))) {
      this._previewGeneration++;
      this.previewing = false;
      this.previewState = null;
      this.result = null;
      this.error = '';
    }
  }

  private resetState(): void {
    this.inactiveDaysInput = String(BULK_DEFAULT_INACTIVE_DAYS);
    this.action = 'archive';
    this.includePeople = false;
    this.previewing = false;
    this.executing = false;
    this.batchNumber = 0;
    this.error = '';
    this.previewState = null;
    this.result = null;
  }

  private invalidatePreview(): void {
    this._previewGeneration++;
    this.previewing = false;
    this.previewState = null;
    this.result = null;
    this.error = '';
  }

  private addActiveDeleteKeys(keys: string[]): void {
    if (keys.length === 0) return;
    for (const k of keys) this._activeDeleteKeys.add(k);
    if (this.onBulkDeleteKeys) {
      this.onBulkDeleteKeys('add', keys);
    } else {
      this.dispatchEvent(
        new CustomEvent<BulkCleanupDeletingDetail>('bulk-cleanup-deleting', {
          detail: { keys },
          bubbles: true,
          composed: true,
        })
      );
    }
  }

  private removeActiveDeleteKeys(keys: string[]): void {
    if (keys.length === 0) return;
    for (const k of keys) this._activeDeleteKeys.delete(k);
    if (this.onBulkDeleteKeys) {
      this.onBulkDeleteKeys('remove', keys);
    } else {
      this.dispatchEvent(
        new CustomEvent<BulkCleanupDeletingDetail>('bulk-cleanup-delete-settled', {
          detail: { keys },
          bubbles: true,
          composed: true,
        })
      );
    }
  }

  private get dialogTitle(): string {
    return this.mode === 'group' ? 'Clean up inactive threads' : 'Clean up inactive conversations';
  }

  private get dialogSubtitle(): string {
    if (this.mode === 'group') {
      return this.projectName
        ? `Preview and archive or delete inactive threads in ${this.projectName}.`
        : 'Preview and archive or delete inactive threads in this project.';
    }
    return 'Preview and archive or delete inactive direct messages.';
  }

  private get effectiveLimit(): number {
    if (Number.isInteger(this.pageLimit) && this.pageLimit >= 1) {
      return this.pageLimit;
    }
    return BULK_DEFAULT_LIMIT;
  }

  private readonly handleDaysInput = (e: Event): void => {
    this.inactiveDaysInput = (e.target as HTMLInputElement).value;
    this.invalidatePreview();
  };

  private readonly handleActionChange = (e: Event): void => {
    const val = (e.target as HTMLInputElement).value;
    if (val === 'archive' || val === 'delete') {
      this.action = val;
      this.invalidatePreview();
    }
  };

  private readonly handleIncludePeopleChange = (e: Event): void => {
    this.includePeople = Boolean((e.target as HTMLInputElement).checked);
    this.invalidatePreview();
  };

  private readonly handleRequestClose = (e: Event): void => {
    if (e.target !== e.currentTarget) return;
    if (this.executing) {
      e.preventDefault();
      return;
    }
    this.dispatchClose();
  };

  private readonly handleCloseClick = (): void => {
    if (this.executing) return;
    this.dispatchClose();
  };

  private dispatchClose(): void {
    this.dispatchEvent(new CustomEvent('bulk-cleanup-close', { bubbles: true, composed: true }));
  }

  private readonly handlePreview = async (): Promise<void> => {
    const validated = validateInactiveDays(this.inactiveDaysInput);
    if (!validated.valid) {
      this.error = validated.error;
      return;
    }
    if (this.mode === 'group' && !this.projectId) {
      this.error = 'No project selected for thread cleanup.';
      return;
    }

    const gen = ++this._previewGeneration;
    const params: StoredPreviewParams =
      this.mode === 'direct'
        ? {
            action: this.action,
            mode: 'direct',
            projectId: '',
            peerKind: this.includePeople ? 'any' : 'agent',
            limit: this.effectiveLimit,
          }
        : {
            action: this.action,
            mode: 'group',
            projectId: this.projectId,
            limit: this.effectiveLimit,
          };

    this.previewing = true;
    this.error = '';
    this.result = null;
    try {
      const res = await bulkConversationLifecycle({
        action: params.action,
        inactiveDays: validated.days,
        kinds: [params.mode],
        ...(params.mode === 'direct'
          ? { peerKind: params.peerKind }
          : { projectId: params.projectId }),
        dryRun: true,
        limit: params.limit,
      });
      if (gen !== this._previewGeneration || !this.open) {
        return;
      }
      if (!res.ok) {
        this.previewState = null;
        this.error = res.errorMessage;
        return;
      }
      this.previewState = { response: res.data, params };
    } catch (err) {
      if (gen !== this._previewGeneration || !this.open) {
        return;
      }
      this.previewState = null;
      this.error = err instanceof Error ? err.message : 'Failed to preview inactive conversations.';
    } finally {
      if (gen === this._previewGeneration) {
        this.previewing = false;
      }
    }
  };

  private readonly handleConfirm = async (): Promise<void> => {
    const snapshot = this.previewState;
    if (!snapshot || this.executing || this.previewing) return;
    const { response: preview, params } = snapshot;
    const counts = countBulkStatuses(preview.items);
    if (counts.actionable === 0 && !preview.truncated) return;

    this.executing = true;
    this.batchNumber = 1;
    this.error = '';

    const initialPageKeys =
      params.action === 'delete'
        ? preview.items
            .filter((i) => i.status === 'would_delete')
            .map((i) => i.key)
            .filter(Boolean)
        : [];

    try {
      const execResult = await executeBulkConversationLifecycle(
        {
          action: params.action,
          inactiveBefore: preview.inactiveBefore,
          kinds: [params.mode],
          ...(params.mode === 'direct'
            ? { peerKind: params.peerKind }
            : { projectId: params.projectId }),
          limit: params.limit,
        },
        {
          initialPageKeys,
          onBeforePage: (keys) => {
            this.addActiveDeleteKeys(keys);
          },
          onAfterPage: (keys) => {
            this.removeActiveDeleteKeys(keys);
          },
          onPage: (_page, pageNumber) => {
            this.batchNumber = pageNumber + 1;
          },
        }
      );

      this.result = execResult;
      if (!execResult.ok && execResult.errorMessage) {
        this.error = execResult.errorMessage;
      }

      if (execResult.items.length > 0) {
        this.dispatchEvent(
          new CustomEvent<BulkCleanupCompletedDetail>('bulk-cleanup-completed', {
            detail: {
              action: params.action,
              mode: params.mode,
              projectId: params.projectId,
              items: execResult.items,
            },
            bubbles: true,
            composed: true,
          })
        );
      }
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Bulk cleanup failed unexpectedly.';
    } finally {
      if (this._activeDeleteKeys.size > 0) {
        this.removeActiveDeleteKeys([...this._activeDeleteKeys]);
      }
      this.executing = false;
    }
  };

  private formatKind(item: BulkLifecycleItem): string {
    if (item.kind === 'group') return 'Thread';
    return item.peer?.kind === 'user' ? 'DM (person)' : 'DM (agent)';
  }

  private itemIcon(item: BulkLifecycleItem): string {
    if (item.kind === 'group') return 'hash';
    return item.peer?.kind === 'user' ? 'person' : 'robot';
  }

  private itemLabel(item: BulkLifecycleItem): string {
    if (item.displayName) return item.displayName;
    if (item.peer?.name) return item.peer.name;
    return item.key || item.conversationId;
  }

  private renderStatusBadge(item: BulkLifecycleItem) {
    switch (item.status) {
      case 'would_archive':
        return html`<sl-badge variant="primary">Will archive</sl-badge>`;
      case 'would_delete':
        return html`<sl-badge variant="danger">Will delete</sl-badge>`;
      case 'archived':
        return html`<sl-badge variant="success">Archived</sl-badge>`;
      case 'deleted':
        return html`<sl-badge variant="success">Deleted</sl-badge>`;
      case 'skipped':
        return html`<sl-badge variant="warning">Skipped</sl-badge>`;
      case 'error':
        return html`<sl-badge variant="danger">Error</sl-badge>`;
    }
  }

  private renderItemsTable(items: readonly BulkLifecycleItem[], isPreview: boolean) {
    if (items.length === 0) {
      return html`<div class="empty-state" data-bulk-empty>No matching conversations found.</div>`;
    }
    return html`
      <div class="items-scroll">
        <table class="items-table" data-bulk-items-table>
          <thead>
            <tr>
              <th>Conversation</th>
              <th>Kind</th>
              <th>Last activity</th>
              <th>${isPreview ? 'Predicted' : 'Result'}</th>
            </tr>
          </thead>
          <tbody>
            ${items.map((item) => {
              const reasonText = explainBulkReason(item.reason);
              return html`
                <tr
                  data-bulk-item-id=${item.conversationId || item.key}
                  data-bulk-status=${item.status}
                >
                  <td>
                    <div class="conv-cell">
                      <span class="conv-name-row">
                        <sl-icon name=${this.itemIcon(item)} aria-hidden="true"></sl-icon>
                        <span>${this.itemLabel(item)}</span>
                        ${item.archivedAt
                          ? html`<span class="archived-pill">Archived</span>`
                          : nothing}
                      </span>
                    </div>
                  </td>
                  <td class="conv-kind">${this.formatKind(item)}</td>
                  <td>${formatInstantWithZone(item.lastActivityAt)}</td>
                  <td>
                    <div class="status-cell">
                      ${this.renderStatusBadge(item)}
                      ${reasonText
                        ? html`<span class="reason-text" data-bulk-reason=${item.reason ?? ''}
                            >${reasonText}</span
                          >`
                        : nothing}
                    </div>
                  </td>
                </tr>
              `;
            })}
          </tbody>
        </table>
      </div>
    `;
  }

  private renderPreviewSection(preview: BulkLifecycleResponse) {
    const counts = countBulkStatuses(preview.items);
    const actionVerb = preview.action === 'delete' ? 'to delete' : 'to archive';
    const hasActionable = counts.actionable > 0 || preview.truncated;

    return html`
      <div class="section-box" data-bulk-preview>
        <div class="section-header">
          <div class="summary-counts" data-bulk-preview-summary>
            <span> ${counts.actionable}${preview.truncated ? '+' : ''} ${actionVerb} </span>
            ${counts.skipped > 0
              ? html`<sl-badge variant="warning">${counts.skipped} skipped</sl-badge>`
              : nothing}
          </div>
          <span class="cutoff-note">
            Inactive before ${formatInstantWithZone(preview.inactiveBefore)}
          </span>
        </div>
        ${preview.truncated
          ? html`<p class="truncated-note" data-bulk-truncated>
              Showing the first ${preview.items.length} matching conversations. Confirming will
              process all matching conversations in batches.
            </p>`
          : nothing}
        ${this.renderItemsTable(preview.items, true)}
      </div>
      ${preview.action === 'delete' && hasActionable
        ? html`
            <div class="delete-warning" role="alert" data-bulk-delete-warning>
              <sl-icon name="exclamation-triangle" aria-hidden="true"></sl-icon>
              <span>
                ${preview.truncated
                  ? 'Deleting removes these conversations—including more not shown above—for all participants and cannot be undone.'
                  : 'Deleting removes these conversations for all participants and cannot be undone.'}
              </span>
            </div>
          `
        : nothing}
    `;
  }

  private renderResultsSection(result: BulkExecutionResult) {
    const counts = countBulkStatuses(result.items);
    const primaryCount = result.action === 'delete' ? counts.deleted : counts.archived;
    const primaryLabel = result.action === 'delete' ? 'deleted' : 'archived';

    return html`
      <div class="section-box" data-bulk-results>
        <div class="section-header">
          <div class="summary-counts" data-bulk-results-summary role="status" aria-live="polite">
            <sl-badge variant="success">${primaryCount} ${primaryLabel}</sl-badge>
            ${counts.skipped > 0
              ? html`<sl-badge variant="warning">${counts.skipped} skipped</sl-badge>`
              : nothing}
            ${counts.error > 0
              ? html`<sl-badge variant="danger">${counts.error} failed</sl-badge>`
              : nothing}
          </div>
          <span class="cutoff-note">
            ${result.pagesFetched > 1 ? `Completed in ${result.pagesFetched} batches` : 'Completed'}
          </span>
        </div>
        ${result.truncated
          ? html`<p class="truncated-note" data-bulk-results-truncated>
              ${result.stoppedWithErrors || counts.error > 0
                ? 'Some conversations could not be processed. Review the errors below.'
                : 'More matching conversations remain; run cleanup again to continue.'}
            </p>`
          : nothing}
        ${this.renderItemsTable(result.items, false)}
      </div>
    `;
  }

  override render() {
    const daysValidation = validateInactiveDays(this.inactiveDaysInput);
    const preview = this.previewState?.response ?? null;
    const confirmAction = this.previewState?.params.action ?? this.action;
    const previewCounts = preview ? countBulkStatuses(preview.items) : null;
    const confirmDisabled =
      !preview ||
      !previewCounts ||
      (previewCounts.actionable === 0 && !preview.truncated) ||
      this.previewing ||
      this.executing;
    const confirmCountLabel =
      preview && previewCounts && (previewCounts.actionable > 0 || preview.truncated)
        ? ` (${previewCounts.actionable}${preview.truncated ? '+' : ''})`
        : '';

    return html`
      <sl-dialog
        label=${this.dialogTitle}
        ?open=${this.open}
        @sl-request-close=${this.handleRequestClose}
      >
        <p class="subtitle">${this.dialogSubtitle}</p>

        <div class="form-grid">
          <div class="days-row">
            <sl-input
              class="days-input"
              data-bulk-days-input
              label="Inactive for at least (days)"
              type="number"
              min=${String(BULK_MIN_INACTIVE_DAYS)}
              max=${String(BULK_MAX_INACTIVE_DAYS)}
              step="1"
              .value=${this.inactiveDaysInput}
              ?disabled=${this.previewing || this.executing}
              @sl-input=${this.handleDaysInput}
            ></sl-input>
            <sl-button
              class="preview-btn"
              data-bulk-preview-btn
              variant=${preview ? 'default' : 'primary'}
              ?loading=${this.previewing}
              ?disabled=${!daysValidation.valid || this.previewing || this.executing}
              @click=${this.handlePreview}
            >
              Preview
            </sl-button>
          </div>

          ${!daysValidation.valid
            ? html`<p class="validation-error" role="alert" data-bulk-validation-error>
                ${daysValidation.error}
              </p>`
            : nothing}

          <sl-radio-group
            label="Action"
            data-bulk-action-group
            .value=${this.action}
            @sl-change=${this.handleActionChange}
          >
            <sl-radio-button value="archive" ?disabled=${this.previewing || this.executing}>
              <sl-icon slot="prefix" name="archive" aria-hidden="true"></sl-icon>
              Archive
            </sl-radio-button>
            <sl-radio-button value="delete" ?disabled=${this.previewing || this.executing}>
              <sl-icon slot="prefix" name="trash" aria-hidden="true"></sl-icon>
              Delete
            </sl-radio-button>
          </sl-radio-group>

          ${this.mode === 'direct'
            ? html`
                <div class="include-people-block">
                  <sl-checkbox
                    data-bulk-include-people
                    .checked=${this.includePeople}
                    ?disabled=${this.previewing || this.executing}
                    @sl-change=${this.handleIncludePeopleChange}
                  >
                    Include DMs with people
                  </sl-checkbox>
                  <p class="field-help">
                    By default, only direct messages with agents are included.
                  </p>
                </div>
              `
            : nothing}
        </div>

        ${this.error
          ? html`<p class="api-error" role="alert" data-bulk-error>${this.error}</p>`
          : nothing}
        ${this.executing
          ? html`
              <div class="progress-note" role="status" aria-live="polite" data-bulk-progress>
                <sl-spinner aria-hidden="true"></sl-spinner>
                <span>
                  ${this.batchNumber > 1
                    ? `Processing batch ${this.batchNumber}…`
                    : this.action === 'delete'
                      ? 'Deleting conversations…'
                      : 'Archiving conversations…'}
                </span>
              </div>
            `
          : nothing}
        ${this.result
          ? this.renderResultsSection(this.result)
          : preview
            ? this.renderPreviewSection(preview)
            : nothing}

        <div slot="footer" class="footer-actions">
          ${this.result
            ? html`
                <sl-button variant="primary" data-bulk-done-btn @click=${this.handleCloseClick}>
                  Done
                </sl-button>
              `
            : html`
                <sl-button
                  variant="default"
                  data-bulk-cancel-btn
                  ?disabled=${this.executing}
                  @click=${this.handleCloseClick}
                >
                  Cancel
                </sl-button>
                <sl-button
                  data-bulk-confirm-btn
                  variant=${confirmAction === 'delete' ? 'danger' : 'primary'}
                  ?loading=${this.executing}
                  ?disabled=${confirmDisabled}
                  @click=${this.handleConfirm}
                >
                  ${confirmAction === 'delete'
                    ? 'Confirm delete'
                    : 'Confirm archive'}${confirmCountLabel}
                </sl-button>
              `}
        </div>
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-chat-bulk-cleanup-dialog': ScionChatBulkCleanupDialog;
  }
}
