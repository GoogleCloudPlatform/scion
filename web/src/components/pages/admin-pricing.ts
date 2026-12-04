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
 * Admin Pricing page component (`/admin/pricing`).
 *
 * Manages Hub operator pricing overrides and model aliases with If-Match CAS
 * conflict handling, catalog lookup, and quote preview. Presentation-gated by
 * `tokenomics.pricing`; Hub enforces the experiment and `hub.config.read` /
 * `hub.config.update` permissions on all `/api/v1/admin/pricing/*` endpoints.
 *
 * Prospective-only semantics (D-reprice): override and alias edits apply to
 * usage recorded after saving; previously recorded usage is not repriced.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, state } from 'lit/decorators.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import type {
  ListPricingAliasesResponse,
  ListPricingOverridesResponse,
  PricingAlias,
  PricingCatalogResponse,
  PricingImportProblem,
  PricingImportResponse,
  PricingOverride,
  PricingQuoteResponse,
} from '../../shared/types.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  tokenomicsPricingEnabled,
} from '../../utils/feature-flags.js';
import { formatNumber } from '../../utils/format-number.js';
import { DisplayZoneController } from '../../utils/display-zone-controller.js';
import { formatInstantWithZone, formatRelative } from '../../utils/time.js';
import { UNKNOWN_VALUE_DISPLAY } from '../../utils/usage-format.js';
import {
  aliasToFormState,
  buildAliasRequest,
  buildOverrideRequest,
  emptyAliasForm,
  emptyOverrideForm,
  formatIfMatch,
  overrideToFormState,
  renderAliasDialog,
  renderDeleteAliasDialog,
  renderDeleteOverrideDialog,
  renderOverrideDialog,
  type AliasFormState,
  type OverrideFormState,
} from './admin-pricing-dialogs.js';
import {
  formatConfigRevisionEtag,
  MAX_PRICING_CONFIG_BYTES,
  parseImportValidationError,
  parseRevisionFromEtag,
  parseSourceHubRevision,
  renderImportDialog,
  type ImportPreviewSnapshot,
} from './admin-pricing-import.js';
import {
  buildLookupParams,
  buildQuoteRequest,
  defaultLookupForm,
  defaultQuoteForm,
  renderPreviewTab,
  type LookupFormState,
  type QuoteFormState,
} from './admin-pricing-preview.js';

@customElement('scion-page-admin-pricing')
export class ScionPageAdminPricing extends LitElement {
  readonly _zone = new DisplayZoneController(this);
  readonly _dialogKeyboard = new DialogKeyboardController(this);

  @state() private enabled = tokenomicsPricingEnabled();
  @state() private activeTab: 'overrides' | 'aliases' | 'preview' = 'overrides';

  // --- Shared config state ---
  @state() private loading = true;
  @state() private error: string | null = null;
  @state() private pricingRevision = 0;
  @state() private configError: string | null = null;
  @state() private snapshotDates: string[] = [];
  @state() private activeSnapshotDate = '';

  // --- Overrides state ---
  @state() private overrides: PricingOverride[] = [];
  @state() private showOverrideDialog = false;
  @state() private editingOverride: PricingOverride | null = null;
  @state() private editingOverrideEtag: string | null = null;
  @state() private overrideForm: OverrideFormState = emptyOverrideForm();
  @state() private overrideDialogError: string | null = null;
  @state() private overrideDialogConflict = false;
  @state() private overrideDialogSaving = false;
  @state() private deletingOverride: PricingOverride | null = null;
  @state() private deleteOverrideError: string | null = null;
  @state() private deleteOverrideConflict = false;
  @state() private deleteOverrideBusy = false;

  // --- Aliases state ---
  @state() private aliases: PricingAlias[] = [];
  @state() private showAliasDialog = false;
  @state() private editingAlias: PricingAlias | null = null;
  @state() private editingAliasEtag: string | null = null;
  @state() private aliasForm: AliasFormState = emptyAliasForm();
  @state() private aliasDialogError: string | null = null;
  @state() private aliasDialogConflict = false;
  @state() private aliasDialogSaving = false;
  @state() private deletingAlias: PricingAlias | null = null;
  @state() private deleteAliasError: string | null = null;
  @state() private deleteAliasConflict = false;
  @state() private deleteAliasBusy = false;

  // --- Catalog lookup state ---
  @state() private lookupForm: LookupFormState = defaultLookupForm();
  @state() private lookupLoading = false;
  @state() private lookupError: string | null = null;
  @state() private lookupResult: PricingCatalogResponse | null = null;

  // --- Quote preview state ---
  @state() private quoteForm: QuoteFormState = defaultQuoteForm();
  @state() private quoteLoading = false;
  @state() private quoteError: string | null = null;
  @state() private quoteResult: PricingQuoteResponse | null = null;

  // --- Export / Import state ---
  @state() private exporting = false;
  @state() private exportError: string | null = null;
  @state() private exportInvalidWarning: string | null = null;
  @state() private importSuccessMessage: string | null = null;
  @state() private showImportDialog = false;
  @state() private importFileName = '';
  @state() private importRawBody = '';
  @state() private importSourceRevision: number | null = null;
  @state() private importUseCurrentRevision = false;
  @state() private importPreviewLoading = false;
  @state() private importApplying = false;
  @state() private importPreviewedSnapshot: ImportPreviewSnapshot | null = null;
  @state() private importProblems: PricingImportProblem[] = [];
  @state() private importError: string | null = null;
  @state() private importConflict = false;
  @state() private importTooLarge = false;
  private importRequestSeq = 0;
  private importAbortController: AbortController | null = null;

  private readonly boundOnFeatureFlagsChanged = (): void => {
    const next = tokenomicsPricingEnabled();
    if (next !== this.enabled) {
      this.enabled = next;
      if (next) {
        void this.loadAll();
      }
    }
  };

  static override styles = css`
    ${keyboardSafeDialogStyles}

    :host {
      display: block;
    }

    .page-header {
      display: flex;
      flex-wrap: wrap;
      align-items: flex-start;
      justify-content: space-between;
      gap: 1rem;
      margin-bottom: 1.25rem;
    }

    .page-title-block h1 {
      margin: 0 0 0.25rem 0;
      font-size: 1.5rem;
      font-weight: 700;
      color: var(--scion-text);
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .page-title-block p {
      margin: 0;
      font-size: 0.875rem;
      color: var(--scion-text-muted);
      max-width: 52rem;
    }

    .header-meta {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    .prospective-note {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      margin-top: 0.5rem;
      padding: 0.375rem 0.625rem;
      border-radius: var(--scion-radius);
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .config-error-banner {
      margin-bottom: 1.25rem;
    }

    .config-error-title {
      font-weight: 600;
      margin-bottom: 0.25rem;
    }

    .config-error-detail {
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      margin: 0.375rem 0;
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      word-break: break-word;
    }

    .config-error-hint {
      font-size: 0.8125rem;
      margin-top: 0.25rem;
    }

    .panel-toolbar {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      margin: 1rem 0;
    }

    .panel-count {
      font-size: 0.875rem;
      color: var(--scion-text-muted);
    }

    .card {
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      padding: 1.25rem;
      margin-bottom: 1rem;
    }

    .card-title {
      margin: 0 0 0.75rem 0;
      font-size: 1rem;
      font-weight: 600;
      color: var(--scion-text);
      display: flex;
      align-items: center;
      gap: 0.5rem;
    }

    .card-subtitle {
      margin: 0 0 1rem 0;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
    }

    .table-wrap {
      overflow-x: auto;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
    }

    table {
      width: 100%;
      border-collapse: collapse;
      font-size: 0.875rem;
    }

    th,
    td {
      text-align: left;
      padding: 0.5rem 0.625rem;
      border-bottom: 1px solid var(--scion-border);
      vertical-align: top;
    }

    th {
      font-size: 0.75rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.04em;
      color: var(--scion-text-muted);
      background: var(--scion-bg-subtle);
      white-space: nowrap;
    }

    tbody tr:last-child td {
      border-bottom: none;
    }

    .num {
      text-align: right;
      font-variant-numeric: tabular-nums;
      white-space: nowrap;
    }

    .mono {
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
    }

    .muted {
      color: var(--scion-text-muted);
      font-size: 0.8125rem;
    }

    .rate-summary {
      display: flex;
      flex-direction: column;
      gap: 0.125rem;
      font-variant-numeric: tabular-nums;
      font-size: 0.8125rem;
    }

    .actions-cell {
      display: flex;
      gap: 0.375rem;
      justify-content: flex-end;
      white-space: nowrap;
    }

    .empty-state {
      padding: 2rem;
      text-align: center;
      color: var(--scion-text-muted);
      font-size: 0.875rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
    }

    .loading-state {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      padding: 2rem 0;
      color: var(--scion-text-muted);
      font-size: 0.875rem;
    }

    .preview-grid {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(380px, 1fr));
      gap: 1.25rem;
      margin-top: 1rem;
    }

    .form-grid {
      display: grid;
      grid-template-columns: repeat(2, minmax(0, 1fr));
      gap: 0.75rem;
    }

    .form-grid-3 {
      display: grid;
      grid-template-columns: repeat(3, minmax(0, 1fr));
      gap: 0.75rem;
    }

    .form-full {
      grid-column: 1 / -1;
    }

    .form-actions {
      display: flex;
      justify-content: flex-end;
      gap: 0.5rem;
      margin-top: 1rem;
    }

    .dialog-alert {
      margin-bottom: 0.875rem;
    }

    .dialog-note {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0 0 0.875rem 0;
    }

    .result-box {
      margin-top: 1rem;
      padding: 1rem;
      border-radius: var(--scion-radius);
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
    }

    .result-header {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      margin-bottom: 0.75rem;
    }

    .result-total {
      font-size: 1.25rem;
      font-weight: 700;
      color: var(--scion-text);
      font-variant-numeric: tabular-nums;
    }

    .kv-grid {
      display: grid;
      grid-template-columns: repeat(auto-fill, minmax(150px, 1fr));
      gap: 0.625rem 1rem;
      font-size: 0.8125rem;
    }

    .kv-item {
      display: flex;
      flex-direction: column;
      gap: 0.125rem;
    }

    .kv-label {
      font-size: 0.7rem;
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.04em;
      color: var(--scion-text-muted);
    }

    .kv-value {
      color: var(--scion-text);
      font-variant-numeric: tabular-nums;
    }

    .disabled-notice {
      padding: 2rem;
      text-align: center;
      color: var(--scion-text-muted);
      font-size: 0.875rem;
    }

    .import-file-picker {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      padding: 0.875rem;
      border: 1px dashed var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-bg-subtle);
      margin-bottom: 1rem;
    }

    .import-file-picker label {
      font-size: 0.8125rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .import-file-meta {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      overflow-wrap: anywhere;
    }

    .import-diff-section {
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      padding: 0.875rem;
      background: var(--scion-bg-subtle);
      margin-bottom: 0.75rem;
    }

    .import-diff-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      flex-wrap: wrap;
      margin-bottom: 0.5rem;
    }

    .import-diff-title {
      font-size: 0.875rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .import-diff-counts {
      display: flex;
      flex-wrap: wrap;
      gap: 0.375rem;
    }

    .import-diff-keys {
      margin: 0.5rem 0 0 0;
      padding: 0;
      list-style: none;
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
      font-size: 0.75rem;
      font-family: var(--scion-font-mono);
      overflow-wrap: anywhere;
      max-height: 16rem;
      overflow-y: auto;
    }

    .import-diff-key-added {
      color: var(--sl-color-success-700);
    }

    .import-diff-key-changed {
      color: var(--sl-color-warning-700);
    }

    .import-diff-key-removed {
      color: var(--sl-color-danger-700);
    }

    .import-diff-field-list {
      margin: 0.25rem 0 0.375rem 1.25rem;
      padding: 0;
      list-style: none;
      display: flex;
      flex-direction: column;
      gap: 0.125rem;
      font-size: 0.75rem;
      font-family: var(--scion-font-mono);
      color: var(--scion-text-muted);
      overflow-wrap: anywhere;
    }

    .import-diff-field-row {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      flex-wrap: wrap;
      overflow-wrap: anywhere;
    }

    .import-zero-rate-keys {
      overflow-wrap: anywhere;
    }

    .import-problem-truncated {
      padding: 0.5rem 0.625rem;
      border-radius: var(--scion-radius);
      background: var(--sl-color-warning-50);
      border: 1px solid var(--sl-color-warning-300);
      color: var(--sl-color-warning-800);
      font-size: 0.8125rem;
      font-weight: 500;
      overflow-wrap: anywhere;
    }

    .import-problems-list {
      margin: 0.5rem 0 0 0;
      padding: 0;
      list-style: none;
      display: flex;
      flex-direction: column;
      gap: 0.375rem;
      max-height: 14rem;
      overflow-y: auto;
    }

    .import-problem-item {
      padding: 0.5rem 0.625rem;
      border-radius: var(--scion-radius);
      background: var(--scion-surface);
      border: 1px solid var(--sl-color-danger-200);
      font-size: 0.8125rem;
      overflow-wrap: anywhere;
    }

    .import-problem-location {
      font-family: var(--scion-font-mono);
      font-weight: 600;
      color: var(--sl-color-danger-700);
      margin-right: 0.5rem;
      overflow-wrap: anywhere;
    }

    .import-conflict-actions {
      margin-top: 0.625rem;
      display: flex;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    sl-dialog::part(panel) {
      max-width: 42rem;
      width: 92vw;
    }

    @media (max-width: 640px) {
      .form-grid,
      .form-grid-3 {
        grid-template-columns: 1fr;
      }
      .preview-grid {
        grid-template-columns: 1fr;
      }
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    this.enabled = tokenomicsPricingEnabled();
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
    if (this.enabled) {
      void this.loadAll();
    } else {
      this.loading = false;
    }
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFeatureFlagsChanged);
  }

  async loadAll(): Promise<void> {
    if (!this.enabled) return;
    this.loading = true;
    this.error = null;
    try {
      const [ovRes, alRes, catRes] = await Promise.all([
        apiFetch('/api/v1/admin/pricing/overrides'),
        apiFetch('/api/v1/admin/pricing/aliases'),
        apiFetch('/api/v1/admin/pricing/catalog'),
      ]);
      if (!this.isConnected) return;

      if (!ovRes.ok) {
        throw new Error(await extractApiError(ovRes, `Failed to load overrides (${ovRes.status})`));
      }
      if (!alRes.ok) {
        throw new Error(await extractApiError(alRes, `Failed to load aliases (${alRes.status})`));
      }

      const ovData = (await ovRes.json()) as ListPricingOverridesResponse;
      const alData = (await alRes.json()) as ListPricingAliasesResponse;
      this.overrides = ovData.overrides ?? [];
      this.aliases = alData.aliases ?? [];
      this.pricingRevision = Math.max(ovData.pricing_revision ?? 0, alData.pricing_revision ?? 0);
      this.configError = ovData.config_error || alData.config_error || null;

      if (catRes.ok) {
        const catData = (await catRes.json()) as PricingCatalogResponse;
        this.snapshotDates = catData.snapshot_dates ?? [];
        this.activeSnapshotDate = catData.active_snapshot_date ?? '';
        if (catData.config_error && !this.configError) {
          this.configError = catData.config_error;
        }
      }
    } catch (err) {
      if (!this.isConnected) return;
      this.error = err instanceof Error ? err.message : 'Failed to load pricing configuration';
    } finally {
      if (this.isConnected) {
        this.loading = false;
      }
    }
  }

  // -------------------------------------------------------------------------
  // Override CRUD
  // -------------------------------------------------------------------------

  private openCreateOverride(): void {
    this.editingOverride = null;
    this.editingOverrideEtag = null;
    this.overrideForm = emptyOverrideForm();
    this.overrideDialogError = null;
    this.overrideDialogConflict = false;
    this.showOverrideDialog = true;
  }

  private openEditOverride(ov: PricingOverride): void {
    this.editingOverride = ov;
    this.editingOverrideEtag = formatIfMatch(ov.updated_at);
    this.overrideForm = overrideToFormState(ov);
    this.overrideDialogError = null;
    this.overrideDialogConflict = false;
    this.showOverrideDialog = true;
  }

  private async saveOverride(): Promise<void> {
    const built = buildOverrideRequest(this.overrideForm);
    if (!built.ok) {
      this.overrideDialogError = built.error;
      return;
    }
    const { payload } = built;

    this.overrideDialogSaving = true;
    this.overrideDialogError = null;
    this.overrideDialogConflict = false;

    try {
      const headers: Record<string, string> = { 'Content-Type': 'application/json' };
      let res: Response;
      if (this.editingOverride) {
        if (this.editingOverrideEtag) {
          headers['If-Match'] = this.editingOverrideEtag;
        }
        res = await apiFetch(
          `/api/v1/admin/pricing/overrides/${encodeURIComponent(this.editingOverride.id)}`,
          {
            method: 'PUT',
            headers,
            body: JSON.stringify(payload),
          }
        );
        if (res.status === 412) {
          this.overrideDialogConflict = true;
          this.overrideDialogError =
            'This pricing override was modified concurrently (412 Precondition Failed). The list has been refreshed — close and re-open Edit to retry with the latest revision.';
          await this.loadAll();
          return;
        }
      } else {
        res = await apiFetch('/api/v1/admin/pricing/overrides', {
          method: 'POST',
          headers,
          body: JSON.stringify(payload),
        });
      }

      if (!res.ok) {
        this.overrideDialogError = await extractApiError(
          res,
          `Failed to save pricing override (${res.status})`
        );
        return;
      }

      this.showOverrideDialog = false;
      this.editingOverride = null;
      await this.loadAll();
    } catch (err) {
      this.overrideDialogError =
        err instanceof Error ? err.message : 'Failed to save pricing override';
    } finally {
      this.overrideDialogSaving = false;
    }
  }

  private openDeleteOverride(ov: PricingOverride): void {
    this.deletingOverride = ov;
    this.deleteOverrideError = null;
    this.deleteOverrideConflict = false;
  }

  private async confirmDeleteOverride(): Promise<void> {
    const ov = this.deletingOverride;
    if (!ov) return;

    this.deleteOverrideBusy = true;
    this.deleteOverrideError = null;
    this.deleteOverrideConflict = false;
    try {
      const headers: Record<string, string> = {};
      const etag = formatIfMatch(ov.updated_at);
      if (etag) {
        headers['If-Match'] = etag;
      }
      const res = await apiFetch(`/api/v1/admin/pricing/overrides/${encodeURIComponent(ov.id)}`, {
        method: 'DELETE',
        headers,
      });
      if (res.status === 412) {
        this.deleteOverrideConflict = true;
        this.deleteOverrideError =
          'This pricing override was modified concurrently (412 Precondition Failed). The list has been refreshed — close and retry if you still want to delete it.';
        await this.loadAll();
        return;
      }
      if (!res.ok) {
        this.deleteOverrideError = await extractApiError(
          res,
          `Failed to delete pricing override (${res.status})`
        );
        return;
      }
      this.deletingOverride = null;
      await this.loadAll();
    } catch (err) {
      this.deleteOverrideError =
        err instanceof Error ? err.message : 'Failed to delete pricing override';
    } finally {
      this.deleteOverrideBusy = false;
    }
  }

  // -------------------------------------------------------------------------
  // Alias CRUD
  // -------------------------------------------------------------------------

  private openCreateAlias(): void {
    this.editingAlias = null;
    this.editingAliasEtag = null;
    this.aliasForm = emptyAliasForm();
    this.aliasDialogError = null;
    this.aliasDialogConflict = false;
    this.showAliasDialog = true;
  }

  private openEditAlias(al: PricingAlias): void {
    this.editingAlias = al;
    this.editingAliasEtag = formatIfMatch(al.updated_at);
    this.aliasForm = aliasToFormState(al);
    this.aliasDialogError = null;
    this.aliasDialogConflict = false;
    this.showAliasDialog = true;
  }

  private async saveAlias(): Promise<void> {
    const built = buildAliasRequest(this.aliasForm);
    if (!built.ok) {
      this.aliasDialogError = built.error;
      return;
    }
    const { payload } = built;

    this.aliasDialogSaving = true;
    this.aliasDialogError = null;
    this.aliasDialogConflict = false;

    try {
      const headers: Record<string, string> = { 'Content-Type': 'application/json' };
      let res: Response;
      if (this.editingAlias) {
        if (this.editingAliasEtag) {
          headers['If-Match'] = this.editingAliasEtag;
        }
        res = await apiFetch(
          `/api/v1/admin/pricing/aliases/${encodeURIComponent(this.editingAlias.id)}`,
          {
            method: 'PUT',
            headers,
            body: JSON.stringify(payload),
          }
        );
        if (res.status === 412) {
          this.aliasDialogConflict = true;
          this.aliasDialogError =
            'This pricing alias was modified concurrently (412 Precondition Failed). The list has been refreshed — close and re-open Edit to retry with the latest revision.';
          await this.loadAll();
          return;
        }
      } else {
        res = await apiFetch('/api/v1/admin/pricing/aliases', {
          method: 'POST',
          headers,
          body: JSON.stringify(payload),
        });
      }

      if (!res.ok) {
        this.aliasDialogError = await extractApiError(
          res,
          `Failed to save pricing alias (${res.status})`
        );
        return;
      }

      this.showAliasDialog = false;
      this.editingAlias = null;
      await this.loadAll();
    } catch (err) {
      this.aliasDialogError = err instanceof Error ? err.message : 'Failed to save pricing alias';
    } finally {
      this.aliasDialogSaving = false;
    }
  }

  private openDeleteAlias(al: PricingAlias): void {
    this.deletingAlias = al;
    this.deleteAliasError = null;
    this.deleteAliasConflict = false;
  }

  private async confirmDeleteAlias(): Promise<void> {
    const al = this.deletingAlias;
    if (!al) return;

    this.deleteAliasBusy = true;
    this.deleteAliasError = null;
    this.deleteAliasConflict = false;
    try {
      const headers: Record<string, string> = {};
      const etag = formatIfMatch(al.updated_at);
      if (etag) {
        headers['If-Match'] = etag;
      }
      const res = await apiFetch(`/api/v1/admin/pricing/aliases/${encodeURIComponent(al.id)}`, {
        method: 'DELETE',
        headers,
      });
      if (res.status === 412) {
        this.deleteAliasConflict = true;
        this.deleteAliasError =
          'This pricing alias was modified concurrently (412 Precondition Failed). The list has been refreshed — close and retry if you still want to delete it.';
        await this.loadAll();
        return;
      }
      if (!res.ok) {
        this.deleteAliasError = await extractApiError(
          res,
          `Failed to delete pricing alias (${res.status})`
        );
        return;
      }
      this.deletingAlias = null;
      await this.loadAll();
    } catch (err) {
      this.deleteAliasError = err instanceof Error ? err.message : 'Failed to delete pricing alias';
    } finally {
      this.deleteAliasBusy = false;
    }
  }

  // -------------------------------------------------------------------------
  // Export / Import config
  // -------------------------------------------------------------------------

  private async handleExportConfig(): Promise<void> {
    this.exporting = true;
    this.exportError = null;
    this.exportInvalidWarning = null;
    try {
      const res = await apiFetch('/api/v1/admin/pricing/export');
      if (!res.ok) {
        this.exportError = await extractApiError(
          res,
          `Failed to export pricing configuration (${res.status})`
        );
        return;
      }
      const etagRev = parseRevisionFromEtag(res.headers.get('ETag'));
      const downloadRev = etagRev ?? this.pricingRevision;
      const validHeader = res.headers.get('X-Scion-Pricing-Config-Valid');
      if (validHeader === 'false') {
        this.exportInvalidWarning =
          'The exported pricing configuration is currently invalid (X-Scion-Pricing-Config-Valid: false). Fix the validation errors in the exported JSON before re-importing.';
      }
      const rawText = await res.text();
      let formatted = rawText;
      try {
        formatted = JSON.stringify(JSON.parse(rawText), null, 2) + '\n';
      } catch {
        // Keep raw response if not parseable.
      }
      const blob = new Blob([formatted], { type: 'application/json' });
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = `scion-pricing-config-rev-${downloadRev}.json`;
      document.body.appendChild(a);
      a.click();
      a.remove();
      URL.revokeObjectURL(url);
    } catch (err) {
      this.exportError =
        err instanceof Error ? err.message : 'Failed to export pricing configuration';
    } finally {
      this.exporting = false;
    }
  }

  private cancelInFlightImportPreview(): number {
    this.importRequestSeq += 1;
    this.importAbortController?.abort();
    this.importAbortController = null;
    return this.importRequestSeq;
  }

  private openImportDialog(): void {
    this.cancelInFlightImportPreview();
    this.showImportDialog = true;
    this.importFileName = '';
    this.importRawBody = '';
    this.importSourceRevision = null;
    this.importUseCurrentRevision = false;
    this.importPreviewLoading = false;
    this.importApplying = false;
    this.importPreviewedSnapshot = null;
    this.importProblems = [];
    this.importError = null;
    this.importConflict = false;
    this.importTooLarge = false;
  }

  private closeImportDialog(): void {
    this.cancelInFlightImportPreview();
    this.showImportDialog = false;
    this.importPreviewLoading = false;
    this.importApplying = false;
    this.importPreviewedSnapshot = null;
  }

  private getImportExpectedRevision(): number {
    if (!this.importUseCurrentRevision && this.importSourceRevision !== null) {
      return this.importSourceRevision;
    }
    return this.pricingRevision;
  }

  private async handleImportFileSelected(e: Event): Promise<void> {
    const input = e.target as HTMLInputElement;
    const file = input.files?.[0];
    if (!file) return;

    const seq = this.cancelInFlightImportPreview();
    this.importFileName = file.name;
    this.importRawBody = '';
    this.importSourceRevision = null;
    this.importPreviewedSnapshot = null;
    this.importProblems = [];
    this.importError = null;
    this.importConflict = false;
    this.importTooLarge = false;
    this.importUseCurrentRevision = false;
    this.importPreviewLoading = false;

    if (file.size === 0) {
      this.importError = `File "${file.name}" is empty (0 bytes). Choose a valid pricing configuration JSON file.`;
      return;
    }

    if (file.size > MAX_PRICING_CONFIG_BYTES) {
      this.importTooLarge = true;
      this.importError = `File "${file.name}" is ${formatNumber(file.size)} bytes, which exceeds the 2 MiB (${formatNumber(MAX_PRICING_CONFIG_BYTES)} bytes) maximum size limit.`;
      return;
    }

    try {
      const text = await file.text();
      if (seq !== this.importRequestSeq) return;
      if (text.length === 0) {
        this.importError = `File "${file.name}" is empty (0 bytes). Choose a valid pricing configuration JSON file.`;
        return;
      }
      this.importRawBody = text;
      this.importSourceRevision = parseSourceHubRevision(text);
      await this.runImportDryRun();
    } catch (err) {
      if (seq !== this.importRequestSeq) return;
      this.importError = err instanceof Error ? err.message : 'Failed to read selected file';
    }
  }

  private async runImportDryRun(): Promise<void> {
    if (!this.importRawBody) return;
    const seq = this.cancelInFlightImportPreview();
    const controller = new AbortController();
    this.importAbortController = controller;

    this.importPreviewLoading = true;
    this.importPreviewedSnapshot = null;
    this.importProblems = [];
    this.importError = null;
    this.importConflict = false;
    this.importTooLarge = false;

    const body = this.importRawBody;
    const expectedRev = this.getImportExpectedRevision();
    const ifMatch = formatConfigRevisionEtag(expectedRev);
    const sourceRev = this.importSourceRevision;
    const useCurrentRev = this.importUseCurrentRevision;

    try {
      const res = await apiFetch('/api/v1/admin/pricing/import?dry_run=true', {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          'If-Match': ifMatch,
        },
        body,
        signal: controller.signal,
      });
      if (seq !== this.importRequestSeq) return;

      if (res.status === 413) {
        this.importTooLarge = true;
        const msg = await extractApiError(
          res,
          `Pricing config document exceeds the maximum size of 2 MiB (${formatNumber(MAX_PRICING_CONFIG_BYTES)} bytes).`
        );
        if (seq !== this.importRequestSeq) return;
        this.importError = msg;
        return;
      }

      if (res.status === 412) {
        await this.loadAll();
        if (seq !== this.importRequestSeq) return;
        this.importConflict = true;
        this.importError =
          sourceRev !== null && !useCurrentRev
            ? `This file was exported from revision #${sourceRev}, which is stale because the Hub pricing configuration has changed concurrently (412 Precondition Failed). Re-export to merge changes, or re-preview against the current Hub revision.`
            : `The Hub pricing configuration changed concurrently (412 Precondition Failed). The page has been refreshed — re-preview against the current revision before applying.`;
        return;
      }

      if (res.status === 400) {
        const bodyText = await res.text();
        if (seq !== this.importRequestSeq) return;
        const parsed = parseImportValidationError(
          bodyText,
          'Pricing configuration validation failed.'
        );
        this.importError = parsed.message;
        this.importProblems = parsed.problems;
        return;
      }

      if (!res.ok) {
        const msg = await extractApiError(res, `Dry-run validation failed (${res.status})`);
        if (seq !== this.importRequestSeq) return;
        this.importError = msg;
        return;
      }

      const diff = (await res.json()) as PricingImportResponse;
      if (seq !== this.importRequestSeq) return;
      this.importPreviewedSnapshot = Object.freeze({ body, ifMatch, diff });
    } catch (err) {
      if (seq !== this.importRequestSeq) return;
      if (err instanceof DOMException && err.name === 'AbortError') return;
      this.importError = err instanceof Error ? err.message : 'Dry-run validation failed';
    } finally {
      if (seq === this.importRequestSeq) {
        this.importPreviewLoading = false;
        if (this.importAbortController === controller) {
          this.importAbortController = null;
        }
      }
    }
  }

  private async applyImport(): Promise<void> {
    const snap = this.importPreviewedSnapshot;
    if (!snap) return;
    const seq = this.importRequestSeq;
    this.importApplying = true;
    this.importError = null;
    this.importConflict = false;
    this.importTooLarge = false;

    try {
      const res = await apiFetch('/api/v1/admin/pricing/import', {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          'If-Match': snap.ifMatch,
        },
        body: snap.body,
      });
      if (seq !== this.importRequestSeq) return;

      if (res.status === 413) {
        this.importTooLarge = true;
        this.importPreviewedSnapshot = null;
        const msg = await extractApiError(
          res,
          `Pricing config document exceeds the maximum size of 2 MiB (${formatNumber(MAX_PRICING_CONFIG_BYTES)} bytes).`
        );
        if (seq !== this.importRequestSeq) return;
        this.importError = msg;
        return;
      }

      if (res.status === 412) {
        this.importPreviewedSnapshot = null;
        await this.loadAll();
        if (seq !== this.importRequestSeq) return;
        this.importConflict = true;
        this.importError =
          'The Hub pricing configuration changed concurrently while applying the import (412 Precondition Failed). The page has been refreshed — re-preview against the current revision before retrying.';
        return;
      }

      if (res.status === 400) {
        const bodyText = await res.text();
        if (seq !== this.importRequestSeq) return;
        const parsed = parseImportValidationError(
          bodyText,
          'Pricing configuration validation failed.'
        );
        this.importPreviewedSnapshot = null;
        this.importError = parsed.message;
        this.importProblems = parsed.problems;
        return;
      }

      if (!res.ok) {
        const msg = await extractApiError(res, `Import failed (${res.status})`);
        if (seq !== this.importRequestSeq) return;
        this.importError = msg;
        return;
      }

      const applied = (await res.json()) as PricingImportResponse;
      if (seq !== this.importRequestSeq) return;
      this.closeImportDialog();
      this.importSuccessMessage = `Pricing configuration imported (revision #${applied.previous_revision} → #${applied.pricing_revision}). Changes apply to usage recorded after saving.`;
      await this.loadAll();
    } catch (err) {
      if (seq !== this.importRequestSeq) return;
      this.importError = err instanceof Error ? err.message : 'Failed to apply import';
    } finally {
      if (seq === this.importRequestSeq) {
        this.importApplying = false;
      }
    }
  }

  private renderImportDialog(): TemplateResult | typeof nothing {
    return renderImportDialog({
      open: this.showImportDialog,
      pricingRevision: this.pricingRevision,
      expectedRevision: this.getImportExpectedRevision(),
      fileName: this.importFileName,
      rawBody: this.importRawBody,
      previewLoading: this.importPreviewLoading,
      applying: this.importApplying,
      previewedSnapshot: this.importPreviewedSnapshot,
      problems: this.importProblems,
      error: this.importError,
      conflict: this.importConflict,
      tooLarge: this.importTooLarge,
      onClose: () => this.closeImportDialog(),
      onFileSelected: (e: Event) => void this.handleImportFileSelected(e),
      onUseCurrentRevision: () => {
        this.importUseCurrentRevision = true;
        void this.runImportDryRun();
      },
      onApply: () => void this.applyImport(),
    });
  }

  // -------------------------------------------------------------------------
  // Catalog lookup & Quote preview
  // -------------------------------------------------------------------------

  private async runLookup(): Promise<void> {
    const built = buildLookupParams(this.lookupForm);
    if (!built.ok) {
      this.lookupError = built.error;
      return;
    }

    this.lookupLoading = true;
    this.lookupError = null;
    try {
      const res = await apiFetch(`/api/v1/admin/pricing/catalog?${built.params.toString()}`);
      if (!res.ok) {
        this.lookupError = await extractApiError(res, `Lookup failed (${res.status})`);
        this.lookupResult = null;
        return;
      }
      this.lookupResult = (await res.json()) as PricingCatalogResponse;
      if (this.lookupResult.config_error) {
        this.configError = this.lookupResult.config_error;
      }
    } catch (err) {
      this.lookupError = err instanceof Error ? err.message : 'Catalog lookup failed';
      this.lookupResult = null;
    } finally {
      this.lookupLoading = false;
    }
  }

  private async runQuote(): Promise<void> {
    const built = buildQuoteRequest(this.quoteForm);
    if (!built.ok) {
      this.quoteError = built.error;
      return;
    }

    this.quoteLoading = true;
    this.quoteError = null;
    try {
      const res = await apiFetch('/api/v1/admin/pricing/quote', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(built.payload),
      });
      if (!res.ok) {
        this.quoteError = await extractApiError(res, `Quote failed (${res.status})`);
        this.quoteResult = null;
        return;
      }
      this.quoteResult = (await res.json()) as PricingQuoteResponse;
      if (this.quoteResult.config_error) {
        this.configError = this.quoteResult.config_error;
      }
    } catch (err) {
      this.quoteError = err instanceof Error ? err.message : 'Quote request failed';
      this.quoteResult = null;
    } finally {
      this.quoteLoading = false;
    }
  }

  // -------------------------------------------------------------------------
  // Render helpers
  // -------------------------------------------------------------------------

  private renderOverridesTab(): TemplateResult {
    return html`
      <div class="panel-toolbar">
        <span class="panel-count" data-testid="pricing-overrides-count">
          ${formatNumber(this.overrides.length)} override${this.overrides.length === 1 ? '' : 's'}
        </span>
        <sl-button
          variant="primary"
          size="small"
          data-testid="pricing-add-override-btn"
          @click=${() => this.openCreateOverride()}
        >
          <sl-icon slot="prefix" name="plus-lg"></sl-icon>
          Add Override
        </sl-button>
      </div>

      ${this.overrides.length === 0
        ? html`
            <div class="empty-state" data-testid="pricing-overrides-empty">
              No operator pricing overrides configured. Embedded catalog rates are in use.
            </div>
          `
        : html`
            <div class="table-wrap">
              <table data-testid="pricing-overrides-table">
                <thead>
                  <tr>
                    <th>Model / Provider</th>
                    <th>Tier / Priority</th>
                    <th>Effective Window (UTC)</th>
                    <th>Rates ($ / 1M)</th>
                    <th>Notes</th>
                    <th class="num">Actions</th>
                  </tr>
                </thead>
                <tbody>
                  ${this.overrides.map(
                    (ov) => html`
                      <tr data-testid="pricing-override-row" data-override-id=${ov.id}>
                        <td>
                          <div class="mono">${ov.model_key}</div>
                          <div class="muted">${ov.provider}</div>
                        </td>
                        <td>
                          <sl-badge variant="neutral">${ov.service_tier}</sl-badge>
                          <span class="muted" style="margin-left: 0.25rem;">P${ov.priority}</span>
                          ${ov.context_tier_threshold_tokens > 0
                            ? html`<div class="muted" style="margin-top: 0.25rem;">
                                &gt; ${formatNumber(ov.context_tier_threshold_tokens)} ctx
                              </div>`
                            : nothing}
                        </td>
                        <td
                          title="${ov.effective_from}${ov.effective_to
                            ? ` – ${ov.effective_to}`
                            : ' – open-ended'}"
                        >
                          <div class="mono">${ov.effective_from.slice(0, 10)}</div>
                          <div class="muted">
                            ${ov.effective_to ? `→ ${ov.effective_to.slice(0, 10)}` : 'Open-ended'}
                          </div>
                        </td>
                        <td>
                          <div class="rate-summary">
                            <span>In: $${ov.input_per_1m} · Out: $${ov.output_per_1m}</span>
                            ${ov.cache_read_per_1m ||
                            ov.cache_write_5m_per_1m ||
                            ov.cache_write_1h_per_1m
                              ? html`<span class="muted">
                                  R: ${ov.cache_read_per_1m ? `$${ov.cache_read_per_1m}` : '—'} ·
                                  W5m:
                                  ${ov.cache_write_5m_per_1m ? `$${ov.cache_write_5m_per_1m}` : '—'}
                                  ${ov.cache_write_1h_per_1m
                                    ? `· W1h: $${ov.cache_write_1h_per_1m}`
                                    : ''}
                                </span>`
                              : nothing}
                            ${ov.speed_multiplier
                              ? html`<span class="muted">Speed: ${ov.speed_multiplier}×</span>`
                              : nothing}
                          </div>
                        </td>
                        <td>
                          <span>${ov.notes || UNKNOWN_VALUE_DISPLAY}</span>
                          <div class="muted">
                            Updated
                            ${formatRelative(ov.updated_at) || formatInstantWithZone(ov.updated_at)}
                          </div>
                        </td>
                        <td>
                          <div class="actions-cell">
                            <sl-button
                              size="small"
                              variant="default"
                              data-testid="pricing-edit-override-btn"
                              @click=${() => this.openEditOverride(ov)}
                            >
                              <sl-icon slot="prefix" name="pencil"></sl-icon>
                              Edit
                            </sl-button>
                            <sl-button
                              size="small"
                              variant="danger"
                              outline
                              data-testid="pricing-delete-override-btn"
                              @click=${() => this.openDeleteOverride(ov)}
                            >
                              <sl-icon slot="prefix" name="trash"></sl-icon>
                              Delete
                            </sl-button>
                          </div>
                        </td>
                      </tr>
                    `
                  )}
                </tbody>
              </table>
            </div>
          `}
    `;
  }

  private renderAliasesTab(): TemplateResult {
    return html`
      <div class="panel-toolbar">
        <span class="panel-count" data-testid="pricing-aliases-count">
          ${formatNumber(this.aliases.length)} alias${this.aliases.length === 1 ? '' : 'es'}
        </span>
        <sl-button
          variant="primary"
          size="small"
          data-testid="pricing-add-alias-btn"
          @click=${() => this.openCreateAlias()}
        >
          <sl-icon slot="prefix" name="plus-lg"></sl-icon>
          Add Alias
        </sl-button>
      </div>

      ${this.aliases.length === 0
        ? html`
            <div class="empty-state" data-testid="pricing-aliases-empty">
              No operator model aliases configured.
            </div>
          `
        : html`
            <div class="table-wrap">
              <table data-testid="pricing-aliases-table">
                <thead>
                  <tr>
                    <th>Alias</th>
                    <th>Target Model Key</th>
                    <th>Notes</th>
                    <th>Updated</th>
                    <th class="num">Actions</th>
                  </tr>
                </thead>
                <tbody>
                  ${this.aliases.map(
                    (al) => html`
                      <tr data-testid="pricing-alias-row" data-alias-id=${al.id}>
                        <td class="mono">${al.alias}</td>
                        <td class="mono">${al.model_key}</td>
                        <td>${al.notes || UNKNOWN_VALUE_DISPLAY}</td>
                        <td class="muted">
                          ${formatRelative(al.updated_at) || formatInstantWithZone(al.updated_at)}
                        </td>
                        <td>
                          <div class="actions-cell">
                            <sl-button
                              size="small"
                              variant="default"
                              data-testid="pricing-edit-alias-btn"
                              @click=${() => this.openEditAlias(al)}
                            >
                              <sl-icon slot="prefix" name="pencil"></sl-icon>
                              Edit
                            </sl-button>
                            <sl-button
                              size="small"
                              variant="danger"
                              outline
                              data-testid="pricing-delete-alias-btn"
                              @click=${() => this.openDeleteAlias(al)}
                            >
                              <sl-icon slot="prefix" name="trash"></sl-icon>
                              Delete
                            </sl-button>
                          </div>
                        </td>
                      </tr>
                    `
                  )}
                </tbody>
              </table>
            </div>
          `}
    `;
  }

  private renderPreviewTab(): TemplateResult {
    return renderPreviewTab({
      snapshotDates: this.snapshotDates,
      lookupForm: this.lookupForm,
      lookupLoading: this.lookupLoading,
      lookupError: this.lookupError,
      lookupResult: this.lookupResult,
      onLookupFormPatch: (patch) => {
        this.lookupForm = { ...this.lookupForm, ...patch };
      },
      onRunLookup: () => void this.runLookup(),
      quoteForm: this.quoteForm,
      quoteLoading: this.quoteLoading,
      quoteError: this.quoteError,
      quoteResult: this.quoteResult,
      onQuoteFormPatch: (patch) => {
        this.quoteForm = { ...this.quoteForm, ...patch };
      },
      onRunQuote: () => void this.runQuote(),
    });
  }

  private renderOverrideDialog(): TemplateResult {
    return renderOverrideDialog({
      open: this.showOverrideDialog,
      isEdit: Boolean(this.editingOverride),
      form: this.overrideForm,
      error: this.overrideDialogError,
      conflict: this.overrideDialogConflict,
      saving: this.overrideDialogSaving,
      onFormPatch: (patch) => {
        this.overrideForm = { ...this.overrideForm, ...patch };
      },
      onClose: () => {
        this.showOverrideDialog = false;
      },
      onSave: () => void this.saveOverride(),
    });
  }

  private renderDeleteOverrideDialog(): TemplateResult {
    return renderDeleteOverrideDialog({
      override: this.deletingOverride,
      error: this.deleteOverrideError,
      conflict: this.deleteOverrideConflict,
      busy: this.deleteOverrideBusy,
      onClose: () => {
        this.deletingOverride = null;
      },
      onConfirm: () => void this.confirmDeleteOverride(),
    });
  }

  private renderAliasDialog(): TemplateResult {
    return renderAliasDialog({
      open: this.showAliasDialog,
      isEdit: Boolean(this.editingAlias),
      form: this.aliasForm,
      error: this.aliasDialogError,
      conflict: this.aliasDialogConflict,
      saving: this.aliasDialogSaving,
      onFormPatch: (patch) => {
        this.aliasForm = { ...this.aliasForm, ...patch };
      },
      onClose: () => {
        this.showAliasDialog = false;
      },
      onSave: () => void this.saveAlias(),
    });
  }

  private renderDeleteAliasDialog(): TemplateResult {
    return renderDeleteAliasDialog({
      alias: this.deletingAlias,
      error: this.deleteAliasError,
      conflict: this.deleteAliasConflict,
      busy: this.deleteAliasBusy,
      onClose: () => {
        this.deletingAlias = null;
      },
      onConfirm: () => void this.confirmDeleteAlias(),
    });
  }

  override render(): TemplateResult {
    if (!this.enabled) {
      return html`
        <div class="disabled-notice" data-testid="admin-pricing-disabled">
          Tokenomics pricing is not enabled on this hub.
        </div>
      `;
    }

    return html`
      <div class="page-header" data-testid="admin-pricing-page">
        <div class="page-title-block">
          <h1>
            <sl-icon name="currency-dollar"></sl-icon>
            Pricing Configuration
          </h1>
          <p>
            Configure operator rate overrides and model aliases, inspect catalog resolution, and
            preview cost estimates.
          </p>
          <div class="prospective-note" data-testid="pricing-prospective-note">
            <sl-icon name="info-circle"></sl-icon>
            <span>Edits apply to usage recorded after saving; stored usage is not repriced.</span>
          </div>
        </div>

        <div class="header-meta">
          <sl-badge variant="neutral" data-testid="pricing-revision-badge">
            Rev #${this.pricingRevision}
          </sl-badge>
          ${this.activeSnapshotDate
            ? html`<sl-badge variant="neutral" data-testid="pricing-snapshot-badge">
                Catalog ${this.activeSnapshotDate}
              </sl-badge>`
            : nothing}
          <sl-button
            size="small"
            variant="default"
            ?loading=${this.exporting}
            data-testid="pricing-export-btn"
            @click=${() => void this.handleExportConfig()}
          >
            <sl-icon slot="prefix" name="download"></sl-icon>
            Export
          </sl-button>
          <sl-button
            size="small"
            variant="default"
            data-testid="pricing-import-btn"
            @click=${() => this.openImportDialog()}
          >
            <sl-icon slot="prefix" name="upload"></sl-icon>
            Import
          </sl-button>
          <sl-button
            size="small"
            variant="default"
            ?loading=${this.loading}
            data-testid="pricing-refresh-btn"
            @click=${() => void this.loadAll()}
          >
            <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
            Refresh
          </sl-button>
        </div>
      </div>

      ${this.importSuccessMessage
        ? html`
            <sl-alert
              variant="success"
              open
              closable
              style="margin-bottom: 1rem;"
              data-testid="pricing-import-success"
              @sl-after-hide=${() => {
                this.importSuccessMessage = null;
              }}
            >
              <sl-icon slot="icon" name="check-circle"></sl-icon>
              ${this.importSuccessMessage}
            </sl-alert>
          `
        : nothing}
      ${this.exportInvalidWarning
        ? html`
            <sl-alert
              variant="warning"
              open
              closable
              style="margin-bottom: 1rem;"
              data-testid="pricing-export-invalid-warning"
              @sl-after-hide=${() => {
                this.exportInvalidWarning = null;
              }}
            >
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              ${this.exportInvalidWarning}
            </sl-alert>
          `
        : nothing}
      ${this.exportError
        ? html`
            <sl-alert
              variant="danger"
              open
              closable
              style="margin-bottom: 1rem;"
              data-testid="pricing-export-error"
              @sl-after-hide=${() => {
                this.exportError = null;
              }}
            >
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              ${this.exportError}
            </sl-alert>
          `
        : nothing}
      ${this.configError
        ? html`
            <sl-alert
              variant="danger"
              open
              class="config-error-banner"
              data-testid="pricing-config-error-banner"
            >
              <sl-icon slot="icon" name="exclamation-octagon"></sl-icon>
              <div class="config-error-title">
                Pricing configuration is invalid — all usage costs are unpriced until fixed
              </div>
              <div class="config-error-detail">${this.configError}</div>
              <div class="config-error-hint">
                Deletes are always allowed; creates and edits are accepted only if they make the
                configuration valid.
              </div>
            </sl-alert>
          `
        : nothing}
      ${this.error
        ? html`
            <sl-alert
              variant="danger"
              open
              style="margin-bottom: 1rem;"
              data-testid="pricing-load-error"
            >
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              ${this.error}
            </sl-alert>
          `
        : nothing}
      ${this.loading && this.overrides.length === 0 && this.aliases.length === 0
        ? html`
            <div class="loading-state" data-testid="pricing-loading">
              <sl-spinner></sl-spinner>
              <span>Loading pricing configuration…</span>
            </div>
          `
        : html`
            <sl-tab-group
              @sl-tab-show=${(e: CustomEvent<{ name: string }>) => {
                if (e.target !== e.currentTarget) return;
                const name = e.detail.name;
                if (name === 'overrides' || name === 'aliases' || name === 'preview') {
                  this.activeTab = name;
                }
              }}
            >
              <sl-tab slot="nav" panel="overrides" ?active=${this.activeTab === 'overrides'}>
                Overrides (${this.overrides.length})
              </sl-tab>
              <sl-tab slot="nav" panel="aliases" ?active=${this.activeTab === 'aliases'}>
                Aliases (${this.aliases.length})
              </sl-tab>
              <sl-tab slot="nav" panel="preview" ?active=${this.activeTab === 'preview'}>
                Lookup &amp; Quote
              </sl-tab>

              <sl-tab-panel name="overrides">${this.renderOverridesTab()}</sl-tab-panel>
              <sl-tab-panel name="aliases">${this.renderAliasesTab()}</sl-tab-panel>
              <sl-tab-panel name="preview">${this.renderPreviewTab()}</sl-tab-panel>
            </sl-tab-group>
          `}
      ${this.renderOverrideDialog()} ${this.renderDeleteOverrideDialog()}
      ${this.renderAliasDialog()} ${this.renderDeleteAliasDialog()} ${this.renderImportDialog()}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-admin-pricing': ScionPageAdminPricing;
  }
}
