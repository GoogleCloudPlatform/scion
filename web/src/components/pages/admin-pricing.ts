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
  PricingAliasRequest,
  PricingCatalogResponse,
  PricingImportDiffSection,
  PricingImportProblem,
  PricingImportResponse,
  PricingOverride,
  PricingOverrideRequest,
  PricingPriceRow,
  PricingQuoteRequest,
  PricingQuoteResponse,
} from '../../shared/types.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  tokenomicsPricingEnabled,
} from '../../utils/feature-flags.js';
import { formatNumber } from '../../utils/format-number.js';
import { DisplayZoneController } from '../../utils/display-zone-controller.js';
import { formatInstantWithZone, formatRelative } from '../../utils/time.js';
import { formatUsdMicros, UNKNOWN_VALUE_DISPLAY } from '../../utils/usage-format.js';

interface OverrideFormState {
  modelKey: string;
  provider: string;
  serviceTier: string;
  contextTierThresholdTokens: string;
  effectiveFrom: string;
  effectiveTo: string;
  inputPer1M: string;
  outputPer1M: string;
  cacheReadPer1M: string;
  cacheWrite5mPer1M: string;
  cacheWrite1hPer1M: string;
  speedMultiplier: string;
  priority: string;
  notes: string;
}

interface AliasFormState {
  alias: string;
  modelKey: string;
  notes: string;
}

interface LookupFormState {
  model: string;
  serviceTier: string;
  at: string;
  contextInputTotal: string;
}

interface QuoteFormState {
  model: string;
  serviceTier: string;
  at: string;
  calls: string;
  inputTokens: string;
  outputTokens: string;
  cacheReadTokens: string;
  cacheWriteTokens: string;
  cacheWrite1hTokens: string;
  contextInputTotal: string;
}

const MAX_PRICING_CONFIG_BYTES = 2 * 1024 * 1024; // 2 MiB (matches pkg/pricing.MaxConfigDocumentBytes)

function parseSourceHubRevision(rawJson: string): number | null {
  try {
    const parsed = JSON.parse(rawJson) as { source?: { hub_revision?: unknown } } | null;
    const rev = parsed?.source?.hub_revision;
    if (typeof rev === 'number' && Number.isSafeInteger(rev) && rev >= 0) {
      return rev;
    }
  } catch {
    // Let the server return structured JSON syntax validation errors.
  }
  return null;
}

function parseImportValidationError(
  bodyText: string,
  fallbackMessage: string
): { message: string; problems: PricingImportProblem[] } {
  try {
    const parsed = JSON.parse(bodyText) as {
      error?: {
        message?: string;
        details?: { problems?: Array<{ location?: unknown; message?: unknown }> };
      };
    };
    const msg = parsed?.error?.message || fallbackMessage;
    const rawProblems = parsed?.error?.details?.problems;
    if (Array.isArray(rawProblems)) {
      const problems: PricingImportProblem[] = rawProblems
        .filter((p): p is { location?: unknown; message?: unknown } => Boolean(p))
        .map((p) => ({
          location: typeof p.location === 'string' ? p.location : '',
          message: typeof p.message === 'string' ? p.message : JSON.stringify(p.message ?? ''),
        }));
      return { message: msg, problems };
    }
    return { message: msg, problems: [] };
  } catch {
    return { message: fallbackMessage, problems: [] };
  }
}

function isTruncationProblem(p: PricingImportProblem): boolean {
  return (
    p.location === '' && /additional problem\(s\) omitted|limit of \d+ reached/i.test(p.message)
  );
}

function parseRevisionFromEtag(etag: string | null): number | null {
  if (!etag) return null;
  const trimmed = etag.trim().replace(/^"|"$/g, '');
  const match = /^rev-(\d+)$/.exec(trimmed);
  if (!match) return null;
  const rev = Number.parseInt(match[1], 10);
  return Number.isSafeInteger(rev) && rev >= 0 ? rev : null;
}

function formatConfigRevisionEtag(rev: number): string {
  return `"rev-${rev}"`;
}

function defaultEffectiveFromUtc(): string {
  const now = new Date();
  now.setMilliseconds(0);
  return now.toISOString().replace(/\.\d{3}Z$/, 'Z');
}

function emptyOverrideForm(): OverrideFormState {
  return {
    modelKey: '',
    provider: '',
    serviceTier: 'default',
    contextTierThresholdTokens: '0',
    effectiveFrom: defaultEffectiveFromUtc(),
    effectiveTo: '',
    inputPer1M: '',
    outputPer1M: '',
    cacheReadPer1M: '',
    cacheWrite5mPer1M: '',
    cacheWrite1hPer1M: '',
    speedMultiplier: '',
    priority: '100',
    notes: '',
  };
}

function emptyAliasForm(): AliasFormState {
  return {
    alias: '',
    modelKey: '',
    notes: '',
  };
}

function formatIfMatch(updatedAt: string | undefined): string | null {
  const trimmed = (updatedAt || '').trim();
  if (!trimmed || Number.isNaN(Date.parse(trimmed))) {
    return null;
  }
  return `"${trimmed}"`;
}

function optionalString(raw: string): string | undefined {
  const trimmed = raw.trim();
  return trimmed === '' ? undefined : trimmed;
}

function parseOptionalNonNegInt(raw: string): number | undefined {
  const trimmed = raw.trim();
  if (trimmed === '') return undefined;
  const n = Number(trimmed);
  if (!Number.isInteger(n) || n < 0) return Number.NaN;
  return n;
}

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
  @state() private lookupForm: LookupFormState = {
    model: '',
    serviceTier: '',
    at: '',
    contextInputTotal: '',
  };
  @state() private lookupLoading = false;
  @state() private lookupError: string | null = null;
  @state() private lookupResult: PricingCatalogResponse | null = null;

  // --- Quote preview state ---
  @state() private quoteForm: QuoteFormState = {
    model: '',
    serviceTier: 'default',
    at: '',
    calls: '1',
    inputTokens: '100000',
    outputTokens: '25000',
    cacheReadTokens: '0',
    cacheWriteTokens: '0',
    cacheWrite1hTokens: '0',
    contextInputTotal: '',
  };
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
  @state() private importPreviewedSnapshot: Readonly<{
    body: string;
    ifMatch: string;
    diff: PricingImportResponse;
  }> | null = null;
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
    }

    .import-diff-field-row {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      flex-wrap: wrap;
    }

    .import-problem-truncated {
      padding: 0.5rem 0.625rem;
      border-radius: var(--scion-radius);
      background: var(--sl-color-warning-50);
      border: 1px solid var(--sl-color-warning-300);
      color: var(--sl-color-warning-800);
      font-size: 0.8125rem;
      font-weight: 500;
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
    }

    .import-problem-location {
      font-family: var(--scion-font-mono);
      font-weight: 600;
      color: var(--sl-color-danger-700);
      margin-right: 0.5rem;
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
    this.overrideForm = {
      modelKey: ov.model_key,
      provider: ov.provider,
      serviceTier: ov.service_tier || 'default',
      contextTierThresholdTokens: String(ov.context_tier_threshold_tokens ?? 0),
      effectiveFrom: ov.effective_from,
      effectiveTo: ov.effective_to ?? '',
      inputPer1M: ov.input_per_1m,
      outputPer1M: ov.output_per_1m,
      cacheReadPer1M: ov.cache_read_per_1m ?? '',
      cacheWrite5mPer1M: ov.cache_write_5m_per_1m ?? '',
      cacheWrite1hPer1M: ov.cache_write_1h_per_1m ?? '',
      speedMultiplier: ov.speed_multiplier ?? '',
      priority: String(ov.priority ?? 100),
      notes: ov.notes ?? '',
    };
    this.overrideDialogError = null;
    this.overrideDialogConflict = false;
    this.showOverrideDialog = true;
  }

  private async saveOverride(): Promise<void> {
    const f = this.overrideForm;
    const modelKey = f.modelKey.trim();
    const provider = f.provider.trim();
    const effectiveFrom = f.effectiveFrom.trim();
    const inputPer1M = f.inputPer1M.trim();
    const outputPer1M = f.outputPer1M.trim();

    if (!modelKey) {
      this.overrideDialogError = 'Model key is required.';
      return;
    }
    if (!provider) {
      this.overrideDialogError = 'Provider is required.';
      return;
    }
    if (!effectiveFrom) {
      this.overrideDialogError = 'Effective From timestamp (RFC3339 UTC) is required.';
      return;
    }
    if (!inputPer1M || !outputPer1M) {
      this.overrideDialogError = 'Input and output rates per 1M tokens are required.';
      return;
    }

    const threshold = Number(f.contextTierThresholdTokens.trim() || '0');
    if (!Number.isInteger(threshold) || threshold < 0) {
      this.overrideDialogError = 'Context tier threshold must be a non-negative integer.';
      return;
    }

    const priority = Number(f.priority.trim() || '100');
    if (!Number.isInteger(priority) || priority < 100) {
      this.overrideDialogError = 'Priority must be an integer >= 100.';
      return;
    }

    const payload: PricingOverrideRequest = {
      model_key: modelKey,
      provider,
      service_tier: f.serviceTier || 'default',
      context_tier_threshold_tokens: threshold,
      effective_from: effectiveFrom,
      effective_to: optionalString(f.effectiveTo) ?? null,
      input_per_1m: inputPer1M,
      output_per_1m: outputPer1M,
      cache_read_per_1m: optionalString(f.cacheReadPer1M) ?? null,
      cache_write_5m_per_1m: optionalString(f.cacheWrite5mPer1M) ?? null,
      cache_write_1h_per_1m: optionalString(f.cacheWrite1hPer1M) ?? null,
      speed_multiplier: optionalString(f.speedMultiplier) ?? null,
      priority,
    };
    const notes = optionalString(f.notes);
    if (notes !== undefined) {
      payload.notes = notes;
    }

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
    this.aliasForm = {
      alias: al.alias,
      modelKey: al.model_key,
      notes: al.notes ?? '',
    };
    this.aliasDialogError = null;
    this.aliasDialogConflict = false;
    this.showAliasDialog = true;
  }

  private async saveAlias(): Promise<void> {
    const alias = this.aliasForm.alias.trim();
    const modelKey = this.aliasForm.modelKey.trim();
    if (!alias) {
      this.aliasDialogError = 'Alias name is required.';
      return;
    }
    if (!modelKey) {
      this.aliasDialogError = 'Target model key is required.';
      return;
    }

    const payload: PricingAliasRequest = {
      alias,
      model_key: modelKey,
    };
    const notes = optionalString(this.aliasForm.notes);
    if (notes !== undefined) {
      payload.notes = notes;
    }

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

  private collectZeroRateKeys(diff: PricingImportResponse['diff']): string[] {
    const keys = new Set<string>();
    for (const section of [diff.overrides, diff.aliases]) {
      for (const k of section.zero_rate_keys ?? []) {
        keys.add(k);
      }
      for (const row of section.added_details ?? []) {
        if (row.fields.some((f) => f.zero_rate)) {
          keys.add(row.key);
        }
      }
      for (const row of section.changed_details ?? []) {
        if (row.changes.some((c) => c.zero_rate)) {
          keys.add(row.key);
        }
      }
    }
    return Array.from(keys);
  }

  private renderImportDiffSection(
    title: string,
    section: PricingImportDiffSection
  ): TemplateResult {
    const addedDetails = section.added_details ?? [];
    const changedDetails = section.changed_details ?? [];
    const addedKeys = section.added_keys ?? [];
    const changedKeys = section.changed_keys ?? [];
    const removedKeys = section.removed_keys ?? [];
    const hasAdded = addedDetails.length > 0 || addedKeys.length > 0;
    const hasChanged = changedDetails.length > 0 || changedKeys.length > 0;
    const hasRemoved = removedKeys.length > 0;

    return html`
      <div class="import-diff-section">
        <div class="import-diff-header">
          <span class="import-diff-title">${title}</span>
          <div class="import-diff-counts">
            <sl-badge variant="success">+${section.added} added</sl-badge>
            <sl-badge variant="warning">~${section.changed} changed</sl-badge>
            <sl-badge variant="danger">-${section.removed} removed</sl-badge>
            <sl-badge variant="neutral">${section.unchanged} unchanged</sl-badge>
          </div>
        </div>
        ${hasAdded || hasChanged || hasRemoved
          ? html`
              <ul class="import-diff-keys">
                ${addedDetails.length > 0
                  ? addedDetails.map(
                      (row) => html`
                        <li class="import-diff-key-added" data-testid="pricing-import-added-row">
                          <span>+ ${row.key}</span>
                          ${row.fields.length > 0
                            ? html`
                                <ul class="import-diff-field-list">
                                  ${row.fields.map(
                                    (f) => html`
                                      <li class="import-diff-field-row">
                                        <span>${f.field}: ${f.value}</span>
                                        ${f.zero_rate
                                          ? html`<sl-badge
                                              variant="warning"
                                              data-testid="pricing-import-zero-rate-badge"
                                              >Zero rate</sl-badge
                                            >`
                                          : nothing}
                                      </li>
                                    `
                                  )}
                                </ul>
                              `
                            : nothing}
                        </li>
                      `
                    )
                  : addedKeys.map((k) => html`<li class="import-diff-key-added">+ ${k}</li>`)}
                ${changedDetails.length > 0
                  ? changedDetails.map(
                      (row) => html`
                        <li
                          class="import-diff-key-changed"
                          data-testid="pricing-import-changed-row"
                        >
                          <span>~ ${row.key}</span>
                          ${row.changes.length > 0
                            ? html`
                                <ul class="import-diff-field-list">
                                  ${row.changes.map(
                                    (c) => html`
                                      <li class="import-diff-field-row">
                                        <span>${c.field}: ${c.old} → ${c.new}</span>
                                        ${c.zero_rate
                                          ? html`<sl-badge
                                              variant="warning"
                                              data-testid="pricing-import-zero-rate-badge"
                                              >Zero rate</sl-badge
                                            >`
                                          : nothing}
                                      </li>
                                    `
                                  )}
                                </ul>
                              `
                            : nothing}
                        </li>
                      `
                    )
                  : changedKeys.map((k) => html`<li class="import-diff-key-changed">~ ${k}</li>`)}
                ${removedKeys.map((k) => html`<li class="import-diff-key-removed">- ${k}</li>`)}
              </ul>
            `
          : html`<div class="import-file-meta">No changes in this section.</div>`}
      </div>
    `;
  }

  private renderImportDialog(): TemplateResult | typeof nothing {
    if (!this.showImportDialog) return nothing;
    const displayedIfMatch =
      this.importPreviewedSnapshot?.ifMatch ??
      formatConfigRevisionEtag(this.getImportExpectedRevision());
    const canApply =
      Boolean(this.importPreviewedSnapshot) &&
      !this.importPreviewLoading &&
      !this.importApplying &&
      !this.importConflict &&
      !this.importTooLarge &&
      !this.importError &&
      this.importProblems.length === 0;

    return html`
      <sl-dialog
        label="Import Pricing Configuration"
        open
        data-testid="pricing-import-dialog"
        @sl-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.closeImportDialog();
        }}
      >
        <sl-alert
          variant="primary"
          open
          style="margin-bottom: 1rem;"
          data-testid="pricing-import-notice"
        >
          <sl-icon slot="icon" name="info-circle"></sl-icon>
          Importing <strong>replaces the entire pricing configuration</strong> (all overrides and
          aliases) atomically. Changes apply prospectively to usage recorded after saving.
        </sl-alert>

        <div class="import-file-picker">
          <label for="pricing-import-file-input">Pricing config JSON file (max 2 MiB)</label>
          <input
            id="pricing-import-file-input"
            type="file"
            accept=".json,application/json"
            data-testid="pricing-import-file-input"
            @change=${(e: Event) => void this.handleImportFileSelected(e)}
          />
          ${this.importFileName
            ? html`<div class="import-file-meta">
                Selected: <strong>${this.importFileName}</strong> · CAS If-Match:
                <span class="mono">${displayedIfMatch}</span>
              </div>`
            : html`<div class="import-file-meta">
                Choose a <code>scion.pricing-config</code> v1 JSON file to run a dry-run diff
                preview before applying.
              </div>`}
        </div>

        ${this.importPreviewLoading
          ? html`
              <div class="loading-state" data-testid="pricing-import-loading">
                <sl-spinner></sl-spinner>
                <span>Validating and computing diff…</span>
              </div>
            `
          : nothing}
        ${this.importTooLarge
          ? html`
              <sl-alert
                variant="danger"
                open
                style="margin-bottom: 1rem;"
                data-testid="pricing-import-too-large"
              >
                <sl-icon slot="icon" name="exclamation-octagon"></sl-icon>
                <strong>File too large (413):</strong> ${this.importError}
              </sl-alert>
            `
          : nothing}
        ${this.importConflict
          ? html`
              <sl-alert
                variant="warning"
                open
                style="margin-bottom: 1rem;"
                data-testid="pricing-import-conflict"
              >
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                <div><strong>Revision conflict (412):</strong> ${this.importError}</div>
                ${this.importRawBody && !this.importPreviewLoading
                  ? html`
                      <div class="import-conflict-actions">
                        <sl-button
                          size="small"
                          variant="warning"
                          data-testid="pricing-import-use-current-rev-btn"
                          @click=${() => {
                            this.importUseCurrentRevision = true;
                            void this.runImportDryRun();
                          }}
                        >
                          Re-preview against current Rev #${this.pricingRevision}
                        </sl-button>
                      </div>
                    `
                  : nothing}
              </sl-alert>
            `
          : nothing}
        ${!this.importTooLarge && !this.importConflict && this.importError
          ? html`
              <sl-alert
                variant="danger"
                open
                style="margin-bottom: 1rem;"
                data-testid="pricing-import-error"
              >
                <sl-icon slot="icon" name="exclamation-octagon"></sl-icon>
                <div>${this.importError}</div>
                ${this.importProblems.length > 0
                  ? html`
                      <ul class="import-problems-list" data-testid="pricing-import-problems">
                        ${this.importProblems.map((p) =>
                          isTruncationProblem(p)
                            ? html`
                                <li
                                  class="import-problem-truncated"
                                  data-testid="pricing-import-problems-truncated"
                                >
                                  ${p.message}
                                </li>
                              `
                            : html`
                                <li
                                  class="import-problem-item"
                                  data-testid="pricing-import-problem-item"
                                >
                                  <span
                                    class="import-problem-location"
                                    data-testid="pricing-import-problem-location"
                                    >${p.location || '(root)'}</span
                                  >
                                  <span>${p.message}</span>
                                </li>
                              `
                        )}
                      </ul>
                    `
                  : nothing}
              </sl-alert>
            `
          : nothing}
        ${this.importPreviewedSnapshot
          ? (() => {
              const previewDiff = this.importPreviewedSnapshot.diff;
              const zeroRateKeys = this.collectZeroRateKeys(previewDiff.diff);
              return html`
                <div data-testid="pricing-import-diff">
                  ${zeroRateKeys.length > 0
                    ? html`
                        <sl-alert
                          variant="warning"
                          open
                          style="margin-bottom: 0.75rem;"
                          data-testid="pricing-import-zero-rate-warning"
                        >
                          <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                          <div>
                            <strong>Zero-rate warning:</strong> One or more imported overrides set a
                            rate to <code>0</code> (matching tokens will be priced at $0.00):
                            <span class="mono import-zero-rate-keys"
                              >${zeroRateKeys.join(', ')}</span
                            >
                          </div>
                        </sl-alert>
                      `
                    : nothing}
                  <div
                    style="font-size: 0.8125rem; color: var(--scion-text-muted); margin-bottom: 0.5rem;"
                  >
                    Dry-run preview against Hub revision
                    <strong>#${previewDiff.previous_revision}</strong>:
                  </div>
                  ${this.renderImportDiffSection('Overrides', previewDiff.diff.overrides)}
                  ${this.renderImportDiffSection('Aliases', previewDiff.diff.aliases)}
                </div>
              `;
            })()
          : nothing}

        <sl-button
          slot="footer"
          variant="primary"
          ?loading=${this.importApplying}
          ?disabled=${!canApply}
          data-testid="pricing-import-apply-btn"
          @click=${() => void this.applyImport()}
        >
          Apply Import
        </sl-button>
        <sl-button slot="footer" @click=${() => this.closeImportDialog()}>Cancel</sl-button>
      </sl-dialog>
    `;
  }

  // -------------------------------------------------------------------------
  // Catalog lookup & Quote preview
  // -------------------------------------------------------------------------

  private async runLookup(): Promise<void> {
    const model = this.lookupForm.model.trim();
    if (!model) {
      this.lookupError = 'Enter a model name to look up.';
      return;
    }
    const params = new URLSearchParams({ model });
    if (this.lookupForm.serviceTier.trim()) {
      params.set('service_tier', this.lookupForm.serviceTier.trim());
    }
    if (this.lookupForm.at.trim()) {
      params.set('at', this.lookupForm.at.trim());
    }
    if (this.lookupForm.contextInputTotal.trim()) {
      params.set('context_input_total', this.lookupForm.contextInputTotal.trim());
    }

    this.lookupLoading = true;
    this.lookupError = null;
    try {
      const res = await apiFetch(`/api/v1/admin/pricing/catalog?${params.toString()}`);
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
    const model = this.quoteForm.model.trim();
    if (!model) {
      this.quoteError = 'Enter a model name to quote.';
      return;
    }

    const calls = parseOptionalNonNegInt(this.quoteForm.calls);
    const inputTokens = parseOptionalNonNegInt(this.quoteForm.inputTokens);
    const outputTokens = parseOptionalNonNegInt(this.quoteForm.outputTokens);
    const cacheReadTokens = parseOptionalNonNegInt(this.quoteForm.cacheReadTokens);
    const cacheWriteTokens = parseOptionalNonNegInt(this.quoteForm.cacheWriteTokens);
    const cacheWrite1hTokens = parseOptionalNonNegInt(this.quoteForm.cacheWrite1hTokens);
    const contextInputTotal = parseOptionalNonNegInt(this.quoteForm.contextInputTotal);

    if (
      [
        calls,
        inputTokens,
        outputTokens,
        cacheReadTokens,
        cacheWriteTokens,
        cacheWrite1hTokens,
        contextInputTotal,
      ].some((v) => v !== undefined && Number.isNaN(v))
    ) {
      this.quoteError = 'Token counts and calls must be non-negative integers.';
      return;
    }

    const payload: PricingQuoteRequest = { model };
    const serviceTier = optionalString(this.quoteForm.serviceTier);
    if (serviceTier !== undefined) payload.service_tier = serviceTier;
    const at = optionalString(this.quoteForm.at);
    if (at !== undefined) payload.at = at;
    if (calls !== undefined) payload.calls = calls;
    if (inputTokens !== undefined) payload.input_tokens = inputTokens;
    if (outputTokens !== undefined) payload.output_tokens = outputTokens;
    if (cacheReadTokens !== undefined) payload.cache_read_tokens = cacheReadTokens;
    if (cacheWriteTokens !== undefined) payload.cache_write_tokens = cacheWriteTokens;
    if (cacheWrite1hTokens !== undefined) payload.cache_write_1h_tokens = cacheWrite1hTokens;
    if (contextInputTotal !== undefined) payload.context_input_total = contextInputTotal;

    this.quoteLoading = true;
    this.quoteError = null;
    try {
      const res = await apiFetch('/api/v1/admin/pricing/quote', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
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

  private renderPriceRowSummary(row: PricingPriceRow): TemplateResult {
    return html`
      <div class="kv-grid" style="margin-top: 0.75rem;">
        <div class="kv-item">
          <span class="kv-label">Model Key</span>
          <span class="kv-value mono">${row.model_key}</span>
        </div>
        <div class="kv-item">
          <span class="kv-label">Provider</span>
          <span class="kv-value">${row.provider}</span>
        </div>
        <div class="kv-item">
          <span class="kv-label">Tier / Priority</span>
          <span class="kv-value">${row.service_tier} · P${row.priority}</span>
        </div>
        <div class="kv-item">
          <span class="kv-label">Context Threshold</span>
          <span class="kv-value">${formatNumber(row.context_tier_threshold_tokens)} tokens</span>
        </div>
        <div class="kv-item">
          <span class="kv-label">Input / 1M</span>
          <span class="kv-value">$${row.input}</span>
        </div>
        <div class="kv-item">
          <span class="kv-label">Output / 1M</span>
          <span class="kv-value">$${row.output}</span>
        </div>
        <div class="kv-item">
          <span class="kv-label">Cache Read / 1M</span>
          <span class="kv-value"
            >${row.cache_read ? `$${row.cache_read}` : UNKNOWN_VALUE_DISPLAY}</span
          >
        </div>
        <div class="kv-item">
          <span class="kv-label">Cache Write 5m / 1M</span>
          <span class="kv-value"
            >${row.cache_write_5m ? `$${row.cache_write_5m}` : UNKNOWN_VALUE_DISPLAY}</span
          >
        </div>
        <div class="kv-item">
          <span class="kv-label">Cache Write 1h / 1M</span>
          <span class="kv-value"
            >${row.cache_write_1h ? `$${row.cache_write_1h}` : UNKNOWN_VALUE_DISPLAY}</span
          >
        </div>
        ${row.speed_multiplier
          ? html`
              <div class="kv-item">
                <span class="kv-label">Speed Multiplier</span>
                <span class="kv-value">${row.speed_multiplier}×</span>
              </div>
            `
          : nothing}
      </div>
    `;
  }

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
    const res = this.lookupResult?.resolution;
    const q = this.quoteResult;

    return html`
      <div class="preview-grid">
        <div class="card" data-testid="pricing-lookup-panel">
          <h3 class="card-title">
            <sl-icon name="search"></sl-icon>
            Lookup Model
          </h3>
          <p class="card-subtitle">
            Inspect how a raw model identifier resolves against embedded snapshots
            ${this.snapshotDates.length > 0 ? `(${this.snapshotDates.join(', ')})` : ''}, operator
            overrides, and aliases.
          </p>

          <div class="form-grid">
            <sl-input
              class="form-full"
              size="small"
              label="Model identifier"
              placeholder="e.g. claude-sonnet-4-6 or anthropic/claude-sonnet-4-6"
              data-testid="pricing-lookup-model-input"
              .value=${this.lookupForm.model}
              @sl-input=${(e: Event) => {
                this.lookupForm = {
                  ...this.lookupForm,
                  model: (e.target as HTMLInputElement).value,
                };
              }}
            ></sl-input>

            <sl-select
              size="small"
              label="Service tier"
              data-testid="pricing-lookup-tier-select"
              .value=${this.lookupForm.serviceTier}
              @sl-change=${(e: Event) => {
                this.lookupForm = {
                  ...this.lookupForm,
                  serviceTier: (e.target as HTMLSelectElement).value,
                };
              }}
            >
              <sl-option value="">default</sl-option>
              <sl-option value="priority">priority</sl-option>
              <sl-option value="flex">flex</sl-option>
            </sl-select>

            <sl-input
              size="small"
              label="Context input tokens (optional)"
              placeholder="e.g. 250000"
              .value=${this.lookupForm.contextInputTotal}
              @sl-input=${(e: Event) => {
                this.lookupForm = {
                  ...this.lookupForm,
                  contextInputTotal: (e.target as HTMLInputElement).value,
                };
              }}
            ></sl-input>

            <sl-input
              class="form-full"
              size="small"
              label="At timestamp (optional RFC3339)"
              placeholder="Defaults to now (UTC)"
              .value=${this.lookupForm.at}
              @sl-input=${(e: Event) => {
                this.lookupForm = {
                  ...this.lookupForm,
                  at: (e.target as HTMLInputElement).value,
                };
              }}
            ></sl-input>
          </div>

          <div class="form-actions">
            <sl-button
              variant="primary"
              size="small"
              ?loading=${this.lookupLoading}
              data-testid="pricing-lookup-submit-btn"
              @click=${() => void this.runLookup()}
            >
              <sl-icon slot="prefix" name="search"></sl-icon>
              Lookup
            </sl-button>
          </div>

          ${this.lookupError
            ? html`
                <sl-alert variant="danger" open style="margin-top: 0.75rem;">
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.lookupError}
                </sl-alert>
              `
            : nothing}
          ${res
            ? html`
                <div class="result-box" data-testid="pricing-lookup-result">
                  <div class="result-header">
                    <div>
                      <sl-badge
                        variant=${res.status === 'matched'
                          ? 'success'
                          : res.status === 'unpriceable'
                            ? 'warning'
                            : 'danger'}
                      >
                        ${res.status}
                      </sl-badge>
                      ${res.source
                        ? html`<sl-badge variant="primary" style="margin-left: 0.375rem;">
                            ${res.source}
                          </sl-badge>`
                        : nothing}
                    </div>
                    ${res.snapshot_date
                      ? html`<span class="muted">Snapshot ${res.snapshot_date}</span>`
                      : nothing}
                  </div>
                  ${res.canonical_model
                    ? html`<div class="muted">
                        Canonical model: <span class="mono">${res.canonical_model}</span>
                      </div>`
                    : nothing}
                  ${res.reason
                    ? html`<div class="muted" style="margin-top: 0.25rem;">
                        Reason: <span class="mono">${res.reason}</span>
                      </div>`
                    : nothing}
                  ${res.row ? this.renderPriceRowSummary(res.row) : nothing}
                </div>
              `
            : nothing}
        </div>

        <div class="card" data-testid="pricing-quote-panel">
          <h3 class="card-title">
            <sl-icon name="calculator"></sl-icon>
            Quote Preview
          </h3>
          <p class="card-subtitle">
            Preview estimated USD cost for a sample usage event using the active pricing
            configuration.
          </p>

          <div class="form-grid">
            <sl-input
              class="form-full"
              size="small"
              label="Model identifier"
              placeholder="e.g. claude-sonnet-4-6"
              data-testid="pricing-quote-model-input"
              .value=${this.quoteForm.model}
              @sl-input=${(e: Event) => {
                this.quoteForm = {
                  ...this.quoteForm,
                  model: (e.target as HTMLInputElement).value,
                };
              }}
            ></sl-input>

            <sl-select
              size="small"
              label="Service tier"
              .value=${this.quoteForm.serviceTier}
              @sl-change=${(e: Event) => {
                this.quoteForm = {
                  ...this.quoteForm,
                  serviceTier: (e.target as HTMLSelectElement).value,
                };
              }}
            >
              <sl-option value="default">default</sl-option>
              <sl-option value="priority">priority</sl-option>
              <sl-option value="flex">flex</sl-option>
            </sl-select>

            <sl-input
              size="small"
              label="Calls"
              type="number"
              min="0"
              .value=${this.quoteForm.calls}
              @sl-input=${(e: Event) => {
                this.quoteForm = {
                  ...this.quoteForm,
                  calls: (e.target as HTMLInputElement).value,
                };
              }}
            ></sl-input>

            <sl-input
              size="small"
              label="Input tokens"
              type="number"
              min="0"
              .value=${this.quoteForm.inputTokens}
              @sl-input=${(e: Event) => {
                this.quoteForm = {
                  ...this.quoteForm,
                  inputTokens: (e.target as HTMLInputElement).value,
                };
              }}
            ></sl-input>

            <sl-input
              size="small"
              label="Output tokens"
              type="number"
              min="0"
              .value=${this.quoteForm.outputTokens}
              @sl-input=${(e: Event) => {
                this.quoteForm = {
                  ...this.quoteForm,
                  outputTokens: (e.target as HTMLInputElement).value,
                };
              }}
            ></sl-input>

            <sl-input
              size="small"
              label="Cache read tokens"
              type="number"
              min="0"
              .value=${this.quoteForm.cacheReadTokens}
              @sl-input=${(e: Event) => {
                this.quoteForm = {
                  ...this.quoteForm,
                  cacheReadTokens: (e.target as HTMLInputElement).value,
                };
              }}
            ></sl-input>

            <sl-input
              size="small"
              label="Cache write tokens (total)"
              type="number"
              min="0"
              data-testid="pricing-quote-cache-write-input"
              .value=${this.quoteForm.cacheWriteTokens}
              @sl-input=${(e: Event) => {
                this.quoteForm = {
                  ...this.quoteForm,
                  cacheWriteTokens: (e.target as HTMLInputElement).value,
                };
              }}
            ></sl-input>

            <sl-input
              size="small"
              label="Cache write 1h tokens"
              type="number"
              min="0"
              data-testid="pricing-quote-cache-write-1h-input"
              .value=${this.quoteForm.cacheWrite1hTokens}
              @sl-input=${(e: Event) => {
                this.quoteForm = {
                  ...this.quoteForm,
                  cacheWrite1hTokens: (e.target as HTMLInputElement).value,
                };
              }}
            ></sl-input>

            <sl-input
              size="small"
              label="Context input tokens (optional)"
              type="number"
              min="0"
              placeholder="e.g. 250000"
              data-testid="pricing-quote-context-input"
              .value=${this.quoteForm.contextInputTotal}
              @sl-input=${(e: Event) => {
                this.quoteForm = {
                  ...this.quoteForm,
                  contextInputTotal: (e.target as HTMLInputElement).value,
                };
              }}
            ></sl-input>
          </div>

          <div class="form-actions">
            <sl-button
              variant="primary"
              size="small"
              ?loading=${this.quoteLoading}
              data-testid="pricing-quote-submit-btn"
              @click=${() => void this.runQuote()}
            >
              <sl-icon slot="prefix" name="calculator"></sl-icon>
              Estimate Cost
            </sl-button>
          </div>

          ${this.quoteError
            ? html`
                <sl-alert variant="danger" open style="margin-top: 0.75rem;">
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.quoteError}
                </sl-alert>
              `
            : nothing}
          ${q
            ? html`
                <div class="result-box" data-testid="pricing-quote-result">
                  <div class="result-header">
                    <div>
                      <span class="kv-label">Est. Cost</span>
                      <div class="result-total" data-testid="pricing-quote-total">
                        ${formatUsdMicros(q.cost_usd_micros)}
                      </div>
                    </div>
                    <sl-badge
                      variant=${q.cost_source === 'unpriced'
                        ? 'danger'
                        : q.cost_source === 'override'
                          ? 'primary'
                          : 'success'}
                    >
                      ${q.cost_source}
                    </sl-badge>
                  </div>

                  ${q.unpriced_reason
                    ? html`<div class="muted" style="margin-bottom: 0.5rem;">
                        Unpriced reason: <span class="mono">${q.unpriced_reason}</span>
                      </div>`
                    : nothing}

                  <div class="kv-grid">
                    ${q.canonical_model
                      ? html`<div class="kv-item">
                          <span class="kv-label">Canonical Model</span>
                          <span class="kv-value mono">${q.canonical_model}</span>
                        </div>`
                      : nothing}
                    ${q.total_cost_usd
                      ? html`<div class="kv-item">
                          <span class="kv-label">Exact USD</span>
                          <span class="kv-value mono">$${q.total_cost_usd}</span>
                        </div>`
                      : nothing}
                    ${q.input_cost_usd
                      ? html`<div class="kv-item">
                          <span class="kv-label">Input Cost</span>
                          <span class="kv-value mono">$${q.input_cost_usd}</span>
                        </div>`
                      : nothing}
                    ${q.output_cost_usd
                      ? html`<div class="kv-item">
                          <span class="kv-label">Output Cost</span>
                          <span class="kv-value mono">$${q.output_cost_usd}</span>
                        </div>`
                      : nothing}
                    ${q.cache_read_cost_usd
                      ? html`<div class="kv-item">
                          <span class="kv-label">Cache Read Cost</span>
                          <span class="kv-value mono">$${q.cache_read_cost_usd}</span>
                        </div>`
                      : nothing}
                    ${q.cache_write_5m_cost_usd
                      ? html`<div class="kv-item">
                          <span class="kv-label">Cache Write 5m</span>
                          <span class="kv-value mono">$${q.cache_write_5m_cost_usd}</span>
                        </div>`
                      : nothing}
                    ${q.cache_write_1h_cost_usd
                      ? html`<div class="kv-item" data-testid="pricing-quote-cache-write-1h-cost">
                          <span class="kv-label">Cache Write 1h</span>
                          <span class="kv-value mono">$${q.cache_write_1h_cost_usd}</span>
                        </div>`
                      : nothing}
                    ${q.cache_savings_usd
                      ? html`<div class="kv-item">
                          <span class="kv-label">Est. Cache Savings</span>
                          <span class="kv-value mono">$${q.cache_savings_usd}</span>
                        </div>`
                      : nothing}
                    <div class="kv-item">
                      <span class="kv-label">Summable Tokens</span>
                      <span class="kv-value">${formatNumber(q.summable_tokens)}</span>
                    </div>
                  </div>
                </div>
              `
            : nothing}
        </div>
      </div>
    `;
  }

  private renderOverrideDialog(): TemplateResult {
    const isEdit = Boolean(this.editingOverride);
    return html`
      <sl-dialog
        label=${isEdit ? 'Edit Pricing Override' : 'Add Pricing Override'}
        ?open=${this.showOverrideDialog}
        data-testid="pricing-override-dialog"
        @sl-request-close=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          if (this.overrideDialogSaving) {
            e.preventDefault();
            return;
          }
          this.showOverrideDialog = false;
        }}
      >
        <p class="dialog-note">
          Changes apply prospectively to usage recorded after saving; previously recorded usage is
          not repriced.
        </p>

        ${this.overrideDialogError
          ? html`
              <sl-alert
                variant=${this.overrideDialogConflict ? 'warning' : 'danger'}
                open
                class="dialog-alert"
                data-testid=${this.overrideDialogConflict
                  ? 'pricing-override-conflict-alert'
                  : 'pricing-override-error-alert'}
              >
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${this.overrideDialogError}
              </sl-alert>
            `
          : nothing}

        <div class="form-grid">
          <sl-input
            size="small"
            label="Model key"
            help-text="Canonical lowercase model key (e.g. claude-sonnet-4-6)"
            required
            data-testid="override-model-key-input"
            .value=${this.overrideForm.modelKey}
            @sl-input=${(e: Event) => {
              this.overrideForm = {
                ...this.overrideForm,
                modelKey: (e.target as HTMLInputElement).value,
              };
            }}
          ></sl-input>

          <sl-input
            size="small"
            label="Provider"
            help-text="e.g. anthropic, google, openai"
            required
            data-testid="override-provider-input"
            .value=${this.overrideForm.provider}
            @sl-input=${(e: Event) => {
              this.overrideForm = {
                ...this.overrideForm,
                provider: (e.target as HTMLInputElement).value,
              };
            }}
          ></sl-input>

          <sl-select
            size="small"
            label="Service tier"
            data-testid="override-service-tier-select"
            .value=${this.overrideForm.serviceTier}
            @sl-change=${(e: Event) => {
              this.overrideForm = {
                ...this.overrideForm,
                serviceTier: (e.target as HTMLSelectElement).value,
              };
            }}
          >
            <sl-option value="default">default</sl-option>
            <sl-option value="priority">priority</sl-option>
            <sl-option value="flex">flex</sl-option>
          </sl-select>

          <sl-input
            size="small"
            label="Priority (>= 100)"
            type="number"
            min="100"
            data-testid="override-priority-input"
            .value=${this.overrideForm.priority}
            @sl-input=${(e: Event) => {
              this.overrideForm = {
                ...this.overrideForm,
                priority: (e.target as HTMLInputElement).value,
              };
            }}
          ></sl-input>

          <sl-input
            size="small"
            label="Effective from (RFC3339 UTC)"
            placeholder="2026-12-03T00:00:00Z"
            required
            data-testid="override-effective-from-input"
            .value=${this.overrideForm.effectiveFrom}
            @sl-input=${(e: Event) => {
              this.overrideForm = {
                ...this.overrideForm,
                effectiveFrom: (e.target as HTMLInputElement).value,
              };
            }}
          ></sl-input>

          <sl-input
            size="small"
            label="Effective to (optional, exclusive)"
            placeholder="Leave blank for open-ended"
            data-testid="override-effective-to-input"
            .value=${this.overrideForm.effectiveTo}
            @sl-input=${(e: Event) => {
              this.overrideForm = {
                ...this.overrideForm,
                effectiveTo: (e.target as HTMLInputElement).value,
              };
            }}
          ></sl-input>

          <sl-input
            size="small"
            label="Input rate ($ / 1M tokens)"
            placeholder="e.g. 3.00"
            required
            data-testid="override-input-rate-input"
            .value=${this.overrideForm.inputPer1M}
            @sl-input=${(e: Event) => {
              this.overrideForm = {
                ...this.overrideForm,
                inputPer1M: (e.target as HTMLInputElement).value,
              };
            }}
          ></sl-input>

          <sl-input
            size="small"
            label="Output rate ($ / 1M tokens)"
            placeholder="e.g. 15.00"
            required
            data-testid="override-output-rate-input"
            .value=${this.overrideForm.outputPer1M}
            @sl-input=${(e: Event) => {
              this.overrideForm = {
                ...this.overrideForm,
                outputPer1M: (e.target as HTMLInputElement).value,
              };
            }}
          ></sl-input>

          <sl-input
            size="small"
            label="Cache read ($ / 1M, optional)"
            placeholder="e.g. 0.30"
            .value=${this.overrideForm.cacheReadPer1M}
            @sl-input=${(e: Event) => {
              this.overrideForm = {
                ...this.overrideForm,
                cacheReadPer1M: (e.target as HTMLInputElement).value,
              };
            }}
          ></sl-input>

          <sl-input
            size="small"
            label="Cache write 5m ($ / 1M, optional)"
            placeholder="e.g. 3.75"
            .value=${this.overrideForm.cacheWrite5mPer1M}
            @sl-input=${(e: Event) => {
              this.overrideForm = {
                ...this.overrideForm,
                cacheWrite5mPer1M: (e.target as HTMLInputElement).value,
              };
            }}
          ></sl-input>

          <sl-input
            size="small"
            label="Cache write 1h ($ / 1M, optional)"
            placeholder="e.g. 6.00"
            .value=${this.overrideForm.cacheWrite1hPer1M}
            @sl-input=${(e: Event) => {
              this.overrideForm = {
                ...this.overrideForm,
                cacheWrite1hPer1M: (e.target as HTMLInputElement).value,
              };
            }}
          ></sl-input>

          <sl-input
            size="small"
            label="Context threshold tokens (>= 0)"
            type="number"
            min="0"
            .value=${this.overrideForm.contextTierThresholdTokens}
            @sl-input=${(e: Event) => {
              this.overrideForm = {
                ...this.overrideForm,
                contextTierThresholdTokens: (e.target as HTMLInputElement).value,
              };
            }}
          ></sl-input>

          <sl-input
            size="small"
            label="Speed multiplier (optional, > 0)"
            placeholder="e.g. 1.0"
            .value=${this.overrideForm.speedMultiplier}
            @sl-input=${(e: Event) => {
              this.overrideForm = {
                ...this.overrideForm,
                speedMultiplier: (e.target as HTMLInputElement).value,
              };
            }}
          ></sl-input>

          <sl-input
            size="small"
            label="Notes (optional)"
            placeholder="Contract or negotiated rate reference"
            .value=${this.overrideForm.notes}
            @sl-input=${(e: Event) => {
              this.overrideForm = {
                ...this.overrideForm,
                notes: (e.target as HTMLInputElement).value,
              };
            }}
          ></sl-input>
        </div>

        <div slot="footer" style="display: flex; justify-content: flex-end; gap: 0.5rem;">
          <sl-button
            variant="default"
            size="small"
            ?disabled=${this.overrideDialogSaving}
            @click=${() => {
              this.showOverrideDialog = false;
            }}
          >
            Cancel
          </sl-button>
          <sl-button
            variant="primary"
            size="small"
            ?loading=${this.overrideDialogSaving}
            ?disabled=${this.overrideDialogConflict}
            data-testid="pricing-override-save-btn"
            @click=${() => void this.saveOverride()}
          >
            ${isEdit ? 'Save Changes' : 'Create Override'}
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }

  private renderDeleteOverrideDialog(): TemplateResult {
    const ov = this.deletingOverride;
    return html`
      <sl-dialog
        label="Delete Pricing Override"
        ?open=${Boolean(ov)}
        data-testid="pricing-delete-override-dialog"
        @sl-request-close=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          if (this.deleteOverrideBusy) {
            e.preventDefault();
            return;
          }
          this.deletingOverride = null;
        }}
      >
        ${this.deleteOverrideError
          ? html`
              <sl-alert
                variant=${this.deleteOverrideConflict ? 'warning' : 'danger'}
                open
                class="dialog-alert"
                data-testid="pricing-delete-override-error"
              >
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${this.deleteOverrideError}
              </sl-alert>
            `
          : nothing}
        ${ov
          ? html`
              <p style="margin: 0 0 0.5rem 0;">
                Delete override for <strong class="mono">${ov.model_key}</strong>
                (${ov.service_tier}, priority ${ov.priority})?
              </p>
              <p class="muted" style="margin: 0;">
                Applies to usage recorded after deleting. Previously recorded usage keeps its stored
                estimate.
              </p>
            `
          : nothing}

        <div slot="footer" style="display: flex; justify-content: flex-end; gap: 0.5rem;">
          <sl-button
            variant="default"
            size="small"
            ?disabled=${this.deleteOverrideBusy}
            @click=${() => {
              this.deletingOverride = null;
            }}
          >
            Cancel
          </sl-button>
          <sl-button
            variant="danger"
            size="small"
            ?loading=${this.deleteOverrideBusy}
            ?disabled=${this.deleteOverrideConflict}
            data-testid="pricing-confirm-delete-override-btn"
            @click=${() => void this.confirmDeleteOverride()}
          >
            Delete Override
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }

  private renderAliasDialog(): TemplateResult {
    const isEdit = Boolean(this.editingAlias);
    return html`
      <sl-dialog
        label=${isEdit ? 'Edit Model Alias' : 'Add Model Alias'}
        ?open=${this.showAliasDialog}
        data-testid="pricing-alias-dialog"
        @sl-request-close=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          if (this.aliasDialogSaving) {
            e.preventDefault();
            return;
          }
          this.showAliasDialog = false;
        }}
      >
        <p class="dialog-note">
          Aliases map an unrecognized model identifier to a known catalog or override model key.
          Changes apply to usage recorded after saving.
        </p>

        ${this.aliasDialogError
          ? html`
              <sl-alert
                variant=${this.aliasDialogConflict ? 'warning' : 'danger'}
                open
                class="dialog-alert"
                data-testid=${this.aliasDialogConflict
                  ? 'pricing-alias-conflict-alert'
                  : 'pricing-alias-error-alert'}
              >
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${this.aliasDialogError}
              </sl-alert>
            `
          : nothing}

        <div class="form-grid">
          <sl-input
            class="form-full"
            size="small"
            label="Alias"
            help-text="Lowercase alias name (cannot shadow a catalog model or unpriceable entry)"
            required
            data-testid="alias-name-input"
            .value=${this.aliasForm.alias}
            @sl-input=${(e: Event) => {
              this.aliasForm = {
                ...this.aliasForm,
                alias: (e.target as HTMLInputElement).value,
              };
            }}
          ></sl-input>

          <sl-input
            class="form-full"
            size="small"
            label="Target model key"
            help-text="Must exist in the catalog or an operator override (no alias chains)"
            required
            data-testid="alias-target-input"
            .value=${this.aliasForm.modelKey}
            @sl-input=${(e: Event) => {
              this.aliasForm = {
                ...this.aliasForm,
                modelKey: (e.target as HTMLInputElement).value,
              };
            }}
          ></sl-input>

          <sl-input
            class="form-full"
            size="small"
            label="Notes (optional)"
            placeholder="Reason for alias mapping"
            .value=${this.aliasForm.notes}
            @sl-input=${(e: Event) => {
              this.aliasForm = {
                ...this.aliasForm,
                notes: (e.target as HTMLInputElement).value,
              };
            }}
          ></sl-input>
        </div>

        <div slot="footer" style="display: flex; justify-content: flex-end; gap: 0.5rem;">
          <sl-button
            variant="default"
            size="small"
            ?disabled=${this.aliasDialogSaving}
            @click=${() => {
              this.showAliasDialog = false;
            }}
          >
            Cancel
          </sl-button>
          <sl-button
            variant="primary"
            size="small"
            ?loading=${this.aliasDialogSaving}
            ?disabled=${this.aliasDialogConflict}
            data-testid="pricing-alias-save-btn"
            @click=${() => void this.saveAlias()}
          >
            ${isEdit ? 'Save Changes' : 'Create Alias'}
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }

  private renderDeleteAliasDialog(): TemplateResult {
    const al = this.deletingAlias;
    return html`
      <sl-dialog
        label="Delete Model Alias"
        ?open=${Boolean(al)}
        data-testid="pricing-delete-alias-dialog"
        @sl-request-close=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          if (this.deleteAliasBusy) {
            e.preventDefault();
            return;
          }
          this.deletingAlias = null;
        }}
      >
        ${this.deleteAliasError
          ? html`
              <sl-alert
                variant=${this.deleteAliasConflict ? 'warning' : 'danger'}
                open
                class="dialog-alert"
                data-testid="pricing-delete-alias-error"
              >
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${this.deleteAliasError}
              </sl-alert>
            `
          : nothing}
        ${al
          ? html`
              <p style="margin: 0 0 0.5rem 0;">
                Delete alias <strong class="mono">${al.alias}</strong> &rarr;
                <span class="mono">${al.model_key}</span>?
              </p>
              <p class="muted" style="margin: 0;">Applies to usage recorded after deleting.</p>
            `
          : nothing}

        <div slot="footer" style="display: flex; justify-content: flex-end; gap: 0.5rem;">
          <sl-button
            variant="default"
            size="small"
            ?disabled=${this.deleteAliasBusy}
            @click=${() => {
              this.deletingAlias = null;
            }}
          >
            Cancel
          </sl-button>
          <sl-button
            variant="danger"
            size="small"
            ?loading=${this.deleteAliasBusy}
            ?disabled=${this.deleteAliasConflict}
            data-testid="pricing-confirm-delete-alias-btn"
            @click=${() => void this.confirmDeleteAlias()}
          >
            Delete Alias
          </sl-button>
        </div>
      </sl-dialog>
    `;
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
