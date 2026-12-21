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
 * Shared resource list component
 *
 * Lists file-based resources (templates or harness-configs) for a given scope
 * (project, global, or user) and links each one to its detail/editor page.
 * Used by the project settings Resources section, the Hub Resources page, and
 * the user profile Templates page so they all render identically.
 *
 * It does not handle import — that affordance is rendered by the host page
 * via <scion-resource-import> around this list.
 *
 * Emits a `resource-changed` CustomEvent on mutations:
 *   detail: { action: 'created' | 'cloned' | 'renamed' | 'deleted', kind: ResourceKind, id: string }
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from './dialog-keyboard.js';

import { apiFetch, apiFetchAllPages, extractApiError } from '../../client/api.js';
import { BRANDING_UPDATED_EVENT, getCustomHarnessIconUrl } from '../../client/branding.js';
import { showToast } from '../../utils/toast.js';
import { navigateTo } from '../../client/navigation.js';
import { isTemplateSourceRefreshable } from '../../shared/source-url.js';
import { can, type Capabilities } from '../../shared/types.js';

export type ResourceKind = 'template' | 'harness-config';

/** How many refreshes "Refresh All from Source" runs at the same time. */
export const REFRESH_ALL_CONCURRENCY = 4;

/**
 * Runs fn over items with at most limit calls in flight, and returns the
 * results in item order.
 */
export async function runWithConcurrency<T, R>(
  items: readonly T[],
  limit: number,
  fn: (item: T) => Promise<R>
): Promise<R[]> {
  const results = new Array<R>(items.length);
  let next = 0;
  const worker = async (): Promise<void> => {
    while (next < items.length) {
      const i = next++;
      results[i] = await fn(items[i]);
    }
  };
  const workers = Array.from({ length: Math.max(1, Math.min(limit, items.length)) }, () =>
    worker()
  );
  await Promise.all(workers);
  return results;
}

interface ResourceItem {
  id: string;
  name: string;
  displayName?: string;
  description?: string;
  harness?: string;
  imageStatus?: string;
  sourceUrl?: string;
  _capabilities?: Capabilities;
}

@customElement('scion-resource-list')
export class ScionResourceList extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);
  /** Which resource type to list. */
  @property({ type: String })
  kind: ResourceKind = 'template';

  /** Resource scope: 'project', 'global', or 'user'. */
  @property({ type: String })
  scope: 'project' | 'global' | 'user' = 'project';

  /** Scope id (project id) — required for project scope, omitted for global. */
  @property({ type: String })
  scopeId = '';

  /**
   * Base path for the detail link. The resource segment + id are appended,
   * e.g. `${detailBasePath}/harness-configs/{id}`.
   * Project pages pass `/projects/{id}`; the Hub Resources page passes `/settings`.
   */
  @property({ type: String })
  detailBasePath = '';

  /** Whether to show the Clone action on each row. */
  @property({ type: Boolean })
  canClone = false;

  /** Whether to show the Delete action on each row. */
  @property({ type: Boolean })
  canDelete = false;

  /**
   * When true, the Delete action is also gated per row on the record's own
   * `_capabilities` from the list response: a row offers Delete only when
   * canDelete is set and the hub reports `delete` for that record.
   */
  @property({ type: Boolean })
  recordCapabilities = false;

  /**
   * When true, "Refresh All from Source" is not offered, e.g. because the
   * caller may not reimport these resources (a global template reimport
   * needs template.create_global).
   */
  @property({ type: Boolean })
  hideRefresh = false;

  /** When true, show a "Clone from Global" button above the list. */
  @property({ type: Boolean })
  cloneFromGlobal = false;

  /** When true, show a "Create" button in the list header and handle create dialog. */
  @property({ type: Boolean })
  canCreate = false;

  /** When true, show a "Rename" menu item in each row's action dropdown. */
  @property({ type: Boolean })
  canRename = false;

  @state() private items: ResourceItem[] = [];
  @state() private loading = true;
  @state() private error: string | null = null;

  @state() private cloneTarget: ResourceItem | null = null;
  @state() private deleteTarget: ResourceItem | null = null;
  @state() private actionInProgress = false;
  @state() private actionError = '';
  @state() private cloneName = '';
  @state() private deleteFiles = true;

  @state() private _refreshAllRunning = false;
  @state() private _itemRefreshStatus: Map<
    string,
    'pending' | 'running' | 'success' | 'kept' | 'error'
  > = new Map();
  private _itemRefreshReason: Map<string, string> = new Map();

  private _statusClearTimer: ReturnType<typeof setTimeout> | undefined;

  // Create dialog state
  @state() private createDialogOpen = false;
  @state() private createLoading = false;
  @state() private createError = '';
  @state() private newResourceName = '';
  @state() private newResourceHarness = '';

  // Rename dialog state
  @state() private renameTarget: ResourceItem | null = null;
  @state() private renameName = '';
  @state() private renameLoading = false;
  @state() private renameError = '';

  @state() private globalPickerOpen = false;
  @state() private globalItems: ResourceItem[] = [];
  @state() private globalLoading = false;
  @state() private globalError = '';

  static override styles = css`
    ${keyboardSafeDialogStyles}

    :host {
      display: block;
    }

    .resource-list {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .resource-row {
      display: flex;
      align-items: center;
      gap: 0;
      background: var(--scion-bg-subtle, #f8fafc);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
    }

    .resource-row:hover {
      border-color: var(--scion-primary, #3b82f6);
    }

    .resource-item {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      padding: 0.75rem 1rem;
      flex: 1;
      min-width: 0;
      text-decoration: none;
      color: inherit;
      cursor: pointer;
    }

    .resource-item > sl-icon {
      color: var(--scion-primary, #3b82f6);
      font-size: 1.125rem;
      flex-shrink: 0;
    }

    .resource-badge-icon {
      width: 18px;
      height: 18px;
      object-fit: contain;
      flex-shrink: 0;
      border-radius: var(--scion-radius-sm, 0.25rem);
    }

    .resource-info {
      flex: 1;
      min-width: 0;
    }

    .resource-name {
      font-weight: 600;
      font-size: 0.875rem;
      color: var(--scion-text, #1e293b);
    }

    .resource-meta {
      font-size: 0.75rem;
      color: var(--scion-text-muted, #64748b);
      margin-top: 0.125rem;
    }

    .resource-badge {
      font-size: 0.6875rem;
      padding: 0.125rem 0.5rem;
      border-radius: 9999px;
      background: var(--scion-bg-subtle, #f1f5f9);
      color: var(--scion-text-muted, #64748b);
      border: 1px solid var(--scion-border, #e2e8f0);
      white-space: nowrap;
    }

    .image-status-badge {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      width: 1.25rem;
      height: 1.25rem;
      border-radius: 9999px;
      font-size: 0.6875rem;
      font-weight: 700;
      flex-shrink: 0;
    }
    .image-status-badge.valid {
      background: var(--sl-color-success-100, #dcfce7);
      color: var(--sl-color-success-700, #15803d);
    }
    .image-status-badge.invalid {
      background: var(--sl-color-danger-100, #fee2e2);
      color: var(--sl-color-danger-700, #b91c1c);
    }
    .image-status-badge.unknown {
      background: var(--sl-color-neutral-100, #f1f5f9);
      color: var(--sl-color-neutral-500, #64748b);
    }
    .image-status-badge.error {
      background: var(--sl-color-warning-100, #fef3c7);
      color: var(--sl-color-warning-700, #a16207);
    }

    .row-actions {
      flex-shrink: 0;
      padding-right: 0.5rem;
    }

    .menu-item-danger::part(base) {
      color: var(--sl-color-danger-600, #dc2626);
    }

    .empty {
      text-align: center;
      padding: 2rem 1rem;
      color: var(--scion-text-muted, #64748b);
      font-size: 0.875rem;
    }

    .empty sl-icon {
      font-size: 2rem;
      margin-bottom: 0.5rem;
      display: block;
    }

    .error {
      color: var(--sl-color-danger-600, #dc2626);
      font-size: 0.875rem;
      padding: 0.75rem 1rem;
      background: var(--sl-color-danger-50, #fef2f2);
      border-radius: var(--scion-radius, 0.5rem);
    }

    .dialog-error {
      color: var(--sl-color-danger-600, #dc2626);
      font-size: 0.8125rem;
      margin-top: 0.5rem;
    }

    .dialog-warning {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.8125rem;
      color: var(--sl-color-danger-600, #dc2626);
      margin-top: 0.75rem;
    }

    .global-picker-list {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
      max-height: 400px;
      overflow-y: auto;
    }

    .global-picker-item {
      display: flex;
      align-items: center;
      gap: 0.75rem;
      padding: 0.625rem 0.75rem;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius, 0.5rem);
      cursor: pointer;
      background: var(--scion-surface, #ffffff);
    }

    .global-picker-item:hover {
      border-color: var(--scion-primary, #3b82f6);
      background: var(--scion-bg-subtle, #f8fafc);
    }

    .global-picker-item sl-icon {
      color: var(--scion-primary, #3b82f6);
      font-size: 1rem;
      flex-shrink: 0;
    }

    .global-picker-info {
      flex: 1;
      min-width: 0;
    }

    .global-picker-name {
      font-weight: 600;
      font-size: 0.8125rem;
      color: var(--scion-text, #1e293b);
    }

    .global-picker-desc {
      font-size: 0.75rem;
      color: var(--scion-text-muted, #64748b);
      margin-top: 0.125rem;
    }

    .list-header {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      margin-bottom: 0.75rem;
    }

    .refresh-status {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      width: 1.25rem;
      height: 1.25rem;
      flex-shrink: 0;
    }
    .refresh-status sl-spinner {
      font-size: 0.875rem;
      --track-width: 2px;
    }
    .refresh-status sl-icon {
      font-size: 0.875rem;
    }
    .refresh-status .refresh-success {
      color: var(--sl-color-success-600, #16a34a);
    }
    .refresh-status .refresh-kept {
      color: var(--sl-color-warning-600);
    }
    .refresh-status .refresh-error {
      color: var(--sl-color-danger-600, #dc2626);
    }
    .refresh-status .refresh-pending {
      color: var(--sl-color-neutral-400, #94a3b8);
    }
  `;

  private readonly _onBrandingUpdated = (): void => {
    this.requestUpdate();
  };

  override connectedCallback(): void {
    super.connectedCallback();
    if (typeof window !== 'undefined') {
      window.addEventListener(BRANDING_UPDATED_EVENT, this._onBrandingUpdated);
    }
    void this.load();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    if (typeof window !== 'undefined') {
      window.removeEventListener(BRANDING_UPDATED_EVENT, this._onBrandingUpdated);
    }
    if (this._statusClearTimer) {
      clearTimeout(this._statusClearTimer);
      this._statusClearTimer = undefined;
    }
  }

  override updated(changed: Map<string, unknown>): void {
    if (changed.has('kind') || changed.has('scope') || changed.has('scopeId')) {
      void this.load();
    }
  }

  private get apiResource(): string {
    return this.kind === 'template' ? 'templates' : 'harness-configs';
  }

  private get detailSegment(): string {
    return this.kind === 'template' ? 'templates' : 'harness-configs';
  }

  private get icon(): string {
    return this.kind === 'template' ? 'file-earmark-code' : 'sliders';
  }

  private get kindLabel(): string {
    return this.kind === 'template' ? 'template' : 'harness config';
  }

  /** Public method to refresh the list. */
  async load(): Promise<void> {
    this.loading = true;
    this.error = null;
    try {
      const params = new URLSearchParams({ status: 'active', limit: '100' });
      if (this.scope) params.set('scope', this.scope);
      // scopeId narrows to a single project (both template and harness-config
      // list handlers filter on scope_id); without it scope=project would match
      // every project's resources.
      if (this.scope === 'project' && this.scopeId) params.set('scopeId', this.scopeId);

      const key = this.kind === 'template' ? 'templates' : 'harnessConfigs';
      const list = await apiFetchAllPages<ResourceItem>(
        `/api/v1/${this.apiResource}?${params.toString()}`,
        key
      );
      this.items = list
        .slice()
        .sort((a, b) => (a.displayName || a.name).localeCompare(b.displayName || b.name));
    } catch (err) {
      console.error(`Failed to load ${this.apiResource}:`, err);
      this.error = err instanceof Error ? err.message : `Failed to load ${this.apiResource}`;
    } finally {
      this.loading = false;
    }
  }

  private emitChanged(action: string, id: string, sourceId?: string) {
    this.dispatchEvent(
      new CustomEvent('resource-changed', {
        detail: { action, kind: this.kind, id, sourceId },
        bubbles: true,
        composed: true,
      })
    );
  }

  // ── Delete ──────────────────────────────────────────────────────────

  private openDeleteDialog(item: ResourceItem) {
    this.deleteTarget = item;
    this.deleteFiles = true;
    this.actionError = '';
    this.actionInProgress = false;
  }

  private closeDeleteDialog() {
    this.deleteTarget = null;
    this.actionError = '';
  }

  private async confirmDelete(): Promise<void> {
    if (!this.deleteTarget) return;
    this.actionInProgress = true;
    this.actionError = '';
    try {
      const params = new URLSearchParams({ deleteFiles: String(this.deleteFiles) });
      const response = await apiFetch(
        `/api/v1/${this.apiResource}/${this.deleteTarget.id}?${params.toString()}`,
        { method: 'DELETE' }
      );
      if (!response.ok && response.status !== 204) {
        throw new Error(
          await extractApiError(response, `Failed to delete: HTTP ${response.status}`)
        );
      }
      const deletedId = this.deleteTarget.id;
      this.closeDeleteDialog();
      await this.load();
      this.emitChanged('deleted', deletedId);
    } catch (err) {
      this.actionError = err instanceof Error ? err.message : 'Delete failed';
    } finally {
      this.actionInProgress = false;
    }
  }

  // ── Clone ───────────────────────────────────────────────────────────

  private openCloneDialog(item: ResourceItem) {
    this.cloneTarget = item;
    this.cloneName = `${item.name}-copy`;
    this.actionError = '';
    this.actionInProgress = false;
  }

  private closeCloneDialog() {
    this.cloneTarget = null;
    this.actionError = '';
  }

  private async confirmClone(): Promise<void> {
    if (!this.cloneTarget) return;
    this.actionInProgress = true;
    this.actionError = '';
    try {
      const body: Record<string, string> = { name: this.cloneName };
      if (this.scope) body.scope = this.scope;
      if (this.scope === 'project' && this.scopeId) body.scopeId = this.scopeId;

      const response = await apiFetch(`/api/v1/${this.apiResource}/${this.cloneTarget.id}/clone`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      });
      if (response.status === 409) {
        this.actionError = 'A resource with this slug already exists. Choose a different name.';
        this.actionInProgress = false;
        return;
      }
      if (!response.ok) {
        throw new Error(
          await extractApiError(response, `Failed to clone: HTTP ${response.status}`)
        );
      }
      const created = (await response.json()) as { id?: string };
      const sourceId = this.cloneTarget.id;
      this.closeCloneDialog();
      await this.load();
      this.emitChanged('cloned', created.id ?? '', sourceId);
    } catch (err) {
      this.actionError = err instanceof Error ? err.message : 'Clone failed';
    } finally {
      this.actionInProgress = false;
    }
  }

  // ── Clone from global ──────────────────────────────────────────────

  private async openGlobalPicker(): Promise<void> {
    this.globalPickerOpen = true;
    this.globalError = '';
    this.globalLoading = true;
    this.globalItems = [];
    try {
      const params = new URLSearchParams({ status: 'active', scope: 'global', limit: '100' });
      const key = this.kind === 'template' ? 'templates' : 'harnessConfigs';
      const list = await apiFetchAllPages<ResourceItem>(
        `/api/v1/${this.apiResource}?${params.toString()}`,
        key
      );
      this.globalItems = list
        .slice()
        .sort((a, b) => (a.displayName || a.name).localeCompare(b.displayName || b.name));
    } catch (err) {
      this.globalError = err instanceof Error ? err.message : 'Failed to load global resources';
    } finally {
      this.globalLoading = false;
    }
  }

  private closeGlobalPicker() {
    this.globalPickerOpen = false;
    this.globalItems = [];
    this.globalError = '';
  }

  private selectGlobalItem(item: ResourceItem) {
    this.closeGlobalPicker();
    this.cloneTarget = item;
    this.cloneName = `${item.name}-copy`;
    this.actionError = '';
    this.actionInProgress = false;
  }

  // ── Refresh All from Source ─────────────────────────────────────────

  /**
   * Reload items without showing the global loading spinner.
   * Used after Refresh All to preserve per-row status indicators.
   */
  private async _reloadBackground(): Promise<void> {
    try {
      const params = new URLSearchParams({ status: 'active', limit: '100' });
      if (this.scope) params.set('scope', this.scope);
      if (this.scope === 'project' && this.scopeId) params.set('scopeId', this.scopeId);

      const key = this.kind === 'template' ? 'templates' : 'harnessConfigs';
      const list = await apiFetchAllPages<ResourceItem>(
        `/api/v1/${this.apiResource}?${params.toString()}`,
        key
      );
      this.items = list
        .slice()
        .sort((a, b) => (a.displayName || a.name).localeCompare(b.displayName || b.name));
    } catch (err) {
      console.error(`Failed to background reload ${this.apiResource}:`, err);
    }
  }

  /**
   * Whether an item can be refreshed from its source. Templates need a GitHub
   * source URL (built-in templates and templates without a source are not
   * refreshable); harness configs need any stored source URL.
   */
  private isRefreshable(item: ResourceItem): boolean {
    if (this.kind === 'template') return isTemplateSourceRefreshable(item.sourceUrl);
    return !!item.sourceUrl;
  }

  private async _handleRefreshAll(): Promise<void> {
    if (this._refreshAllRunning || this.hideRefresh) return;
    const refreshable = this.items.filter((item) => this.isRefreshable(item));
    if (refreshable.length === 0) return;

    // Clear any pending status-clear timer from a previous run
    if (this._statusClearTimer) {
      clearTimeout(this._statusClearTimer);
      this._statusClearTimer = undefined;
    }
    this._itemRefreshStatus.clear();
    this._itemRefreshReason.clear();

    this._refreshAllRunning = true;

    // Set all to pending
    for (const item of refreshable) {
      this._itemRefreshStatus.set(item.id, 'pending');
    }
    this.requestUpdate();

    // Run a few at a time: each refresh downloads its whole source on the hub.
    const results = await runWithConcurrency(refreshable, REFRESH_ALL_CONCURRENCY, async (item) => {
      this._itemRefreshStatus.set(item.id, 'running');
      this.requestUpdate();
      try {
        const response = await apiFetch(`/api/v1/${this.apiResource}/${item.id}/reimport`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({}),
        });
        if (!response.ok) {
          const errMsg = await extractApiError(response, `HTTP ${response.status}`);
          throw new Error(errMsg);
        }
        const body = (await response.json().catch(() => null)) as {
          status?: string;
          reason?: string;
          keptCommit?: string;
        } | null;
        if (body?.status === 'not_refreshed') {
          this._itemRefreshStatus.set(item.id, 'kept');
          const reason =
            body.reason ||
            (body.keptCommit
              ? `Not refreshed, keeping ${body.keptCommit.slice(0, 7)}`
              : 'Not refreshed (rate limited)');
          this._itemRefreshReason.set(item.id, reason);
          this.requestUpdate();
          return { id: item.id, name: item.name, outcome: 'kept' as const, reason };
        }
        this._itemRefreshStatus.set(item.id, 'success');
        this.requestUpdate();
        return { id: item.id, name: item.name, outcome: 'success' as const };
      } catch (err) {
        this._itemRefreshStatus.set(item.id, 'error');
        this.requestUpdate();
        return { id: item.id, name: item.name, outcome: 'error' as const, error: err };
      }
    });

    this._refreshAllRunning = false;

    // Show summary toast
    const succeeded = results.filter((r) => r.outcome === 'success').length;
    const kept = results.filter((r) => r.outcome === 'kept').length;
    const failed = results.filter((r) => r.outcome === 'error').length;
    const noun = this.kindLabel;
    if (failed === 0 && kept === 0) {
      showToast(
        `Refreshed ${succeeded} ${noun}${succeeded !== 1 ? 's' : ''} successfully`,
        'success'
      );
    } else if (kept > 0 && failed === 0) {
      showToast(`Refreshed ${succeeded}, kept ${kept} (rate limited)`, 'warning');
    } else if (kept > 0) {
      showToast(`Refreshed ${succeeded}, kept ${kept} (rate limited), ${failed} failed`, 'warning');
    } else {
      showToast(`Refreshed ${succeeded}/${refreshable.length}, ${failed} failed`, 'warning');
    }

    // Reload the list in the background to preserve status indicators
    await this._reloadBackground();

    // Clear status indicators after delay
    this._statusClearTimer = setTimeout(() => {
      this._itemRefreshStatus.clear();
      this._itemRefreshReason.clear();
      this.requestUpdate();
      this._statusClearTimer = undefined;
    }, 3000);
  }

  // ── Render ─────────────────────────────────────────────────────────

  override render() {
    if (this.loading) {
      return html`<div class="empty"><sl-spinner></sl-spinner></div>`;
    }
    if (this.error) {
      return html`<div class="error">${this.error}</div>`;
    }

    const showRefreshAll = !this.hideRefresh && this.items.some((item) => this.isRefreshable(item));

    const hasListHeader =
      (this.cloneFromGlobal && this.canClone) || showRefreshAll || this.canCreate;

    return html`
      ${hasListHeader
        ? html`
            <div class="list-header">
              ${this.canCreate
                ? html`
                    <sl-button
                      size="small"
                      variant="primary"
                      @click=${() => this.openCreateDialog()}
                    >
                      <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                      Create ${this.kind === 'template' ? 'Template' : 'Harness Config'}
                    </sl-button>
                  `
                : nothing}
              ${this.cloneFromGlobal && this.canClone
                ? html`
                    <sl-button
                      size="small"
                      variant="default"
                      @click=${() => this.openGlobalPicker()}
                    >
                      <sl-icon slot="prefix" name="download"></sl-icon>
                      Clone from Global
                    </sl-button>
                  `
                : nothing}
              ${showRefreshAll
                ? html`
                    <sl-button
                      size="small"
                      variant="default"
                      ?loading=${this._refreshAllRunning}
                      ?disabled=${this._refreshAllRunning}
                      @click=${() => this._handleRefreshAll()}
                    >
                      <sl-icon slot="prefix" name="arrow-repeat"></sl-icon>
                      Refresh All from Source
                    </sl-button>
                  `
                : nothing}
            </div>
          `
        : nothing}
      ${this.items.length === 0
        ? this.renderEmpty()
        : html`
            <div class="resource-list">${this.items.map((item) => this.renderItem(item))}</div>
          `}
      ${this.renderDeleteDialog()} ${this.renderCloneDialog()} ${this.renderGlobalPickerDialog()}
      ${this.renderCreateDialog()} ${this.renderRenameDialog()}
    `;
  }

  private renderRefreshStatus(item: ResourceItem) {
    const status = this._itemRefreshStatus.get(item.id);
    if (!status) return nothing;
    switch (status) {
      case 'pending':
        return html`<span class="refresh-status"
          ><sl-icon
            class="refresh-pending"
            name="hourglass-split"
            aria-label="Refresh pending"
          ></sl-icon
        ></span>`;
      case 'running':
        return html`<span class="refresh-status"
          ><sl-spinner aria-label="Refreshing"></sl-spinner
        ></span>`;
      case 'success':
        return html`<span class="refresh-status"
          ><sl-icon
            class="refresh-success"
            name="check-circle"
            aria-label="Refresh successful"
          ></sl-icon
        ></span>`;
      case 'kept': {
        const reason = this._itemRefreshReason.get(item.id) || 'Not refreshed (rate limited)';
        return html`<span class="refresh-status" title=${reason}
          ><sl-icon class="refresh-kept" name="exclamation-triangle" aria-label=${reason}></sl-icon
        ></span>`;
      }
      case 'error':
        return html`<span class="refresh-status"
          ><sl-icon class="refresh-error" name="x-circle" aria-label="Refresh failed"></sl-icon
        ></span>`;
    }
  }

  /** Whether the Delete action is offered for item. */
  private canDeleteItem(item: ResourceItem): boolean {
    if (!this.canDelete) return false;
    return !this.recordCapabilities || can(item._capabilities, 'delete');
  }

  private renderItemIcon(item: ResourceItem) {
    if (this.kind === 'harness-config' && this.scope === 'global' && item.harness) {
      const customUrl = getCustomHarnessIconUrl(item.harness);
      if (customUrl) {
        return html`<img
          class="resource-badge-icon"
          src=${customUrl}
          width="18"
          height="18"
          referrerpolicy="no-referrer"
          alt=""
        />`;
      }
    }
    return html`<sl-icon name=${this.icon}></sl-icon>`;
  }

  private renderItem(item: ResourceItem) {
    const canDelete = this.canDeleteItem(item);
    if (!(this.canClone || this.canRename || canDelete)) {
      return html`
        <a
          href="${this.detailBasePath}/${this.detailSegment}/${item.id}"
          class="resource-row resource-item"
        >
          ${this.renderItemIcon(item)}
          <div class="resource-info">
            <div class="resource-name">${item.displayName || item.name}</div>
            ${item.description ? html`<div class="resource-meta">${item.description}</div>` : ''}
          </div>
          ${item.harness ? html`<span class="resource-badge">${item.harness}</span>` : ''}
          ${item.imageStatus
            ? html`
                <span class="image-status-badge ${item.imageStatus}">
                  ${item.imageStatus === 'valid'
                    ? '✓'
                    : item.imageStatus === 'invalid'
                      ? '✗'
                      : item.imageStatus === 'error'
                        ? '⚠'
                        : '?'}
                </span>
              `
            : ''}
          ${this.renderRefreshStatus(item)}
          <sl-icon
            name="chevron-right"
            style="color: var(--sl-color-neutral-400); font-size: 0.875rem;"
          ></sl-icon>
        </a>
      `;
    }

    return html`
      <div class="resource-row">
        <a href="${this.detailBasePath}/${this.detailSegment}/${item.id}" class="resource-item">
          ${this.renderItemIcon(item)}
          <div class="resource-info">
            <div class="resource-name">${item.displayName || item.name}</div>
            ${item.description ? html`<div class="resource-meta">${item.description}</div>` : ''}
          </div>
          ${item.harness ? html`<span class="resource-badge">${item.harness}</span>` : ''}
          ${item.imageStatus
            ? html`
                <span class="image-status-badge ${item.imageStatus}">
                  ${item.imageStatus === 'valid'
                    ? '✓'
                    : item.imageStatus === 'invalid'
                      ? '✗'
                      : item.imageStatus === 'error'
                        ? '⚠'
                        : '?'}
                </span>
              `
            : ''}
          ${this.renderRefreshStatus(item)}
          <sl-icon
            name="chevron-right"
            style="color: var(--sl-color-neutral-400); font-size: 0.875rem;"
          ></sl-icon>
        </a>
        <div class="row-actions">
          <sl-dropdown placement="bottom-end" hoist>
            <sl-button slot="trigger" size="small" variant="text" caret>
              <sl-icon name="three-dots-vertical"></sl-icon>
            </sl-button>
            <sl-menu>
              ${this.canClone
                ? html`
                    <sl-menu-item @click=${() => this.openCloneDialog(item)}>
                      <sl-icon slot="prefix" name="copy"></sl-icon>
                      Clone
                    </sl-menu-item>
                  `
                : nothing}
              ${this.canRename
                ? html`
                    <sl-menu-item @click=${() => this.openRenameDialog(item)}>
                      <sl-icon slot="prefix" name="pencil"></sl-icon>
                      Rename
                    </sl-menu-item>
                  `
                : nothing}
              ${(this.canClone || this.canRename) && canDelete
                ? html`<sl-divider></sl-divider>`
                : nothing}
              ${canDelete
                ? html`
                    <sl-menu-item
                      class="menu-item-danger"
                      @click=${() => this.openDeleteDialog(item)}
                    >
                      <sl-icon slot="prefix" name="trash"></sl-icon>
                      Delete
                    </sl-menu-item>
                  `
                : nothing}
            </sl-menu>
          </sl-dropdown>
        </div>
      </div>
    `;
  }

  private renderEmpty() {
    const label = this.kind === 'template' ? 'templates' : 'harness configs';
    const scopeLabel =
      this.scope === 'global' ? 'global' : this.scope === 'user' ? 'user' : 'project';
    return html`
      <div class="empty">
        <sl-icon name="file-earmark"></sl-icon>
        <p>No ${scopeLabel} ${label} yet.</p>
      </div>
    `;
  }

  // ── Dialogs ────────────────────────────────────────────────────────

  private renderDeleteDialog() {
    if (!this.deleteTarget) return nothing;
    return html`
      <sl-dialog
        label="Delete ${this.kindLabel}"
        open
        @sl-request-close=${(e: Event) => {
          if (this.actionInProgress) e.preventDefault();
          else this.closeDeleteDialog();
        }}
      >
        <p>
          Are you sure you want to delete
          <strong>${this.deleteTarget.displayName || this.deleteTarget.name}</strong>?
        </p>
        <sl-checkbox
          ?checked=${this.deleteFiles}
          @sl-change=${(e: Event) => {
            this.deleteFiles = (e.target as HTMLInputElement).checked;
          }}
        >
          Also delete stored files
        </sl-checkbox>
        <div class="dialog-warning">
          <sl-icon name="exclamation-triangle"></sl-icon>
          This action cannot be undone.
        </div>
        ${this.actionError ? html`<div class="dialog-error">${this.actionError}</div>` : nothing}
        <div slot="footer">
          <sl-button
            variant="default"
            size="small"
            ?disabled=${this.actionInProgress}
            @click=${() => this.closeDeleteDialog()}
          >
            Cancel
          </sl-button>
          <sl-button
            variant="danger"
            size="small"
            ?loading=${this.actionInProgress}
            ?disabled=${this.actionInProgress}
            @click=${() => this.confirmDelete()}
          >
            Delete
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }

  private renderCloneDialog() {
    if (!this.cloneTarget) return nothing;

    const isFromGlobal =
      this.cloneFromGlobal &&
      (this.scope === 'project' || this.scope === 'user') &&
      !this.items.find((i) => i.id === this.cloneTarget!.id);

    return html`
      <sl-dialog
        label="Clone ${this.kindLabel}"
        open
        @sl-request-close=${(e: Event) => {
          if (this.actionInProgress) e.preventDefault();
          else this.closeCloneDialog();
        }}
      >
        <p>
          Clone <strong>${this.cloneTarget.displayName || this.cloneTarget.name}</strong>
          ${isFromGlobal
            ? html` from global
              ${this.scope === 'user' ? 'into your templates' : 'into this project'}`
            : nothing}.
        </p>
        <sl-input
          label="New name"
          .value=${this.cloneName}
          @sl-input=${(e: Event) => {
            this.cloneName = (e.target as HTMLInputElement).value;
          }}
        ></sl-input>
        ${this.actionError ? html`<div class="dialog-error">${this.actionError}</div>` : nothing}
        <div slot="footer">
          <sl-button
            variant="default"
            size="small"
            ?disabled=${this.actionInProgress}
            @click=${() => this.closeCloneDialog()}
          >
            Cancel
          </sl-button>
          <sl-button
            variant="primary"
            size="small"
            ?loading=${this.actionInProgress}
            ?disabled=${this.actionInProgress || !this.cloneName.trim()}
            @click=${() => this.confirmClone()}
          >
            Clone
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }

  // ── Create dialog ───────────────────────────────────────────────

  private openCreateDialog(): void {
    this.createDialogOpen = true;
    this.createError = '';
    this.createLoading = false;
    this.newResourceName = '';
    this.newResourceHarness = '';
  }

  private closeCreateDialog(): void {
    this.createDialogOpen = false;
    this.createError = '';
  }

  private async confirmCreate(): Promise<void> {
    if (!this.newResourceName.trim()) {
      this.createError = `${this.kind === 'template' ? 'Template' : 'Harness config'} name is required.`;
      return;
    }
    this.createLoading = true;
    this.createError = '';
    try {
      const body: Record<string, string> = {
        name: this.newResourceName.trim(),
        scope: this.scope,
      };
      if (this.scope === 'project' && this.scopeId) {
        body.scopeId = this.scopeId;
      }
      if (this.newResourceHarness.trim()) {
        body.harness = this.newResourceHarness.trim();
      }
      const resp = await apiFetch(`/api/v1/${this.apiResource}`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      });
      if (resp.status === 409) {
        this.createError = 'A resource with this name already exists. Choose a different name.';
        this.createLoading = false;
        return;
      }
      if (!resp.ok) {
        throw new Error(await extractApiError(resp, `Failed to create ${this.kindLabel}`));
      }
      const created = (await resp.json()) as { id: string };
      this.closeCreateDialog();
      showToast(`${this.kind === 'template' ? 'Template' : 'Harness config'} created`, 'success');
      this.emitChanged('created', created.id);
      // Navigate to the new resource's detail page
      navigateTo(`${this.detailBasePath}/${this.detailSegment}/${created.id}`);
    } catch (err) {
      this.createError = err instanceof Error ? err.message : `Failed to create ${this.kindLabel}`;
    } finally {
      this.createLoading = false;
    }
  }

  private renderCreateDialog() {
    if (!this.createDialogOpen) return nothing;
    return html`
      <sl-dialog
        label="Create ${this.kind === 'template' ? 'Template' : 'Harness Config'}"
        open
        @sl-request-close=${(e: Event) => {
          if (this.createLoading) e.preventDefault();
          else this.closeCreateDialog();
        }}
      >
        <p>Create a new ${this.scope === 'user' ? 'personal ' : ''}${this.kindLabel}.</p>
        <sl-input
          label="${this.kind === 'template' ? 'Template' : 'Harness Config'} Name"
          placeholder="My ${this.kind === 'template' ? 'Template' : 'Config'}"
          .value=${this.newResourceName}
          @sl-input=${(e: Event) => (this.newResourceName = (e.target as HTMLInputElement).value)}
          ?disabled=${this.createLoading}
        ></sl-input>
        ${this.kind === 'template'
          ? html`
              <sl-input
                label="Harness (optional)"
                placeholder="e.g. claude-code"
                .value=${this.newResourceHarness}
                @sl-input=${(e: Event) =>
                  (this.newResourceHarness = (e.target as HTMLInputElement).value)}
                ?disabled=${this.createLoading}
                style="margin-top: 1rem;"
              ></sl-input>
            `
          : nothing}
        ${this.createError ? html`<div class="dialog-error">${this.createError}</div>` : nothing}
        <div slot="footer">
          <sl-button
            variant="default"
            size="small"
            ?disabled=${this.createLoading}
            @click=${() => this.closeCreateDialog()}
          >
            Cancel
          </sl-button>
          <sl-button
            variant="primary"
            size="small"
            ?loading=${this.createLoading}
            ?disabled=${this.createLoading || !this.newResourceName.trim()}
            @click=${() => this.confirmCreate()}
          >
            Create ${this.kind === 'template' ? 'Template' : 'Harness Config'}
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }

  // ── Rename dialog ───────────────────────────────────────────────

  private openRenameDialog(item: ResourceItem): void {
    this.renameTarget = item;
    this.renameName = item.displayName || item.name;
    this.renameError = '';
    this.renameLoading = false;
  }

  private closeRenameDialog(): void {
    this.renameTarget = null;
    this.renameError = '';
  }

  private async confirmRename(): Promise<void> {
    if (!this.renameTarget || !this.renameName.trim()) return;
    this.renameLoading = true;
    this.renameError = '';
    try {
      const resp = await apiFetch(`/api/v1/${this.apiResource}/${this.renameTarget.id}`, {
        method: 'PATCH',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name: this.renameName.trim() }),
      });
      if (resp.status === 409) {
        this.renameError = 'A resource with this name already exists. Choose a different name.';
        this.renameLoading = false;
        return;
      }
      if (!resp.ok) {
        throw new Error(await extractApiError(resp, `Failed to rename ${this.kindLabel}`));
      }
      const targetId = this.renameTarget.id;
      this.closeRenameDialog();
      showToast(`${this.kind === 'template' ? 'Template' : 'Harness config'} renamed`, 'success');
      this.emitChanged('renamed', targetId);
      void this.load();
    } catch (err) {
      this.renameError = err instanceof Error ? err.message : `Failed to rename ${this.kindLabel}`;
    } finally {
      this.renameLoading = false;
    }
  }

  private renderRenameDialog() {
    if (!this.renameTarget) return nothing;
    return html`
      <sl-dialog
        label="Rename ${this.kindLabel}"
        open
        @sl-request-close=${(e: Event) => {
          if (this.renameLoading) e.preventDefault();
          else this.closeRenameDialog();
        }}
      >
        <p>Rename <strong>${this.renameTarget.displayName || this.renameTarget.name}</strong>.</p>
        <sl-input
          label="New name"
          .value=${this.renameName}
          @sl-input=${(e: Event) => (this.renameName = (e.target as HTMLInputElement).value)}
          ?disabled=${this.renameLoading}
        ></sl-input>
        ${this.renameError ? html`<div class="dialog-error">${this.renameError}</div>` : nothing}
        <div slot="footer">
          <sl-button
            variant="default"
            size="small"
            ?disabled=${this.renameLoading}
            @click=${() => this.closeRenameDialog()}
          >
            Cancel
          </sl-button>
          <sl-button
            variant="primary"
            size="small"
            ?loading=${this.renameLoading}
            ?disabled=${this.renameLoading || !this.renameName.trim()}
            @click=${() => this.confirmRename()}
          >
            Rename
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }

  private renderGlobalPickerDialog() {
    if (!this.globalPickerOpen) return nothing;
    const label = this.kind === 'template' ? 'templates' : 'harness configs';
    return html`
      <sl-dialog label="Clone from Global" open @sl-request-close=${() => this.closeGlobalPicker()}>
        <p>
          Select a global ${this.kindLabel} to clone
          ${this.scope === 'user' ? 'into your templates' : 'into this project'}.
        </p>
        ${this.globalLoading
          ? html`<div class="empty"><sl-spinner></sl-spinner></div>`
          : this.globalError
            ? html`<div class="dialog-error">${this.globalError}</div>`
            : this.globalItems.length === 0
              ? html`<div class="empty">No global ${label} available.</div>`
              : html`
                  <div class="global-picker-list">
                    ${this.globalItems.map(
                      (item) => html`
                        <div class="global-picker-item" @click=${() => this.selectGlobalItem(item)}>
                          <sl-icon name=${this.icon}></sl-icon>
                          <div class="global-picker-info">
                            <div class="global-picker-name">${item.displayName || item.name}</div>
                            ${item.description
                              ? html`<div class="global-picker-desc">${item.description}</div>`
                              : nothing}
                          </div>
                          ${item.harness
                            ? html`<span class="resource-badge">${item.harness}</span>`
                            : nothing}
                        </div>
                      `
                    )}
                  </div>
                `}
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-resource-list': ScionResourceList;
  }
}
