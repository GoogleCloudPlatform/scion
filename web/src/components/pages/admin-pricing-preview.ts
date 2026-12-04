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
 * Catalog lookup and quote preview form helpers and renderers for `/admin/pricing`.
 */

import { html, nothing, type TemplateResult } from 'lit';

import type {
  PricingCatalogResponse,
  PricingPriceRow,
  PricingQuoteRequest,
  PricingQuoteResponse,
} from '../../shared/types.js';
import { formatNumber } from '../../utils/format-number.js';
import { formatUsdMicros, UNKNOWN_VALUE_DISPLAY } from '../../utils/usage-format.js';
import { optionalString } from './admin-pricing-dialogs.js';

export interface LookupFormState {
  model: string;
  serviceTier: string;
  at: string;
  contextInputTotal: string;
}

export interface QuoteFormState {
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

export function defaultLookupForm(): LookupFormState {
  return {
    model: '',
    serviceTier: '',
    at: '',
    contextInputTotal: '',
  };
}

export function defaultQuoteForm(): QuoteFormState {
  return {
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
}

export function parseOptionalNonNegInt(raw: string): number | undefined {
  const trimmed = raw.trim();
  if (trimmed === '') return undefined;
  const n = Number(trimmed);
  if (!Number.isInteger(n) || n < 0) return Number.NaN;
  return n;
}

export function buildLookupParams(
  form: LookupFormState
): { ok: true; params: URLSearchParams } | { ok: false; error: string } {
  const model = form.model.trim();
  if (!model) {
    return { ok: false, error: 'Enter a model name to look up.' };
  }
  const params = new URLSearchParams({ model });
  if (form.serviceTier.trim()) {
    params.set('service_tier', form.serviceTier.trim());
  }
  if (form.at.trim()) {
    params.set('at', form.at.trim());
  }
  if (form.contextInputTotal.trim()) {
    params.set('context_input_total', form.contextInputTotal.trim());
  }
  return { ok: true, params };
}

export function buildQuoteRequest(
  form: QuoteFormState
): { ok: true; payload: PricingQuoteRequest } | { ok: false; error: string } {
  const model = form.model.trim();
  if (!model) {
    return { ok: false, error: 'Enter a model name to quote.' };
  }

  const calls = parseOptionalNonNegInt(form.calls);
  const inputTokens = parseOptionalNonNegInt(form.inputTokens);
  const outputTokens = parseOptionalNonNegInt(form.outputTokens);
  const cacheReadTokens = parseOptionalNonNegInt(form.cacheReadTokens);
  const cacheWriteTokens = parseOptionalNonNegInt(form.cacheWriteTokens);
  const cacheWrite1hTokens = parseOptionalNonNegInt(form.cacheWrite1hTokens);
  const contextInputTotal = parseOptionalNonNegInt(form.contextInputTotal);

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
    return { ok: false, error: 'Token counts and calls must be non-negative integers.' };
  }

  const payload: PricingQuoteRequest = { model };
  const serviceTier = optionalString(form.serviceTier);
  if (serviceTier !== undefined) payload.service_tier = serviceTier;
  const at = optionalString(form.at);
  if (at !== undefined) payload.at = at;
  if (calls !== undefined) payload.calls = calls;
  if (inputTokens !== undefined) payload.input_tokens = inputTokens;
  if (outputTokens !== undefined) payload.output_tokens = outputTokens;
  if (cacheReadTokens !== undefined) payload.cache_read_tokens = cacheReadTokens;
  if (cacheWriteTokens !== undefined) payload.cache_write_tokens = cacheWriteTokens;
  if (cacheWrite1hTokens !== undefined) payload.cache_write_1h_tokens = cacheWrite1hTokens;
  if (contextInputTotal !== undefined) payload.context_input_total = contextInputTotal;

  return { ok: true, payload };
}

export function renderPriceRowSummary(row: PricingPriceRow): TemplateResult {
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

export interface PreviewTabProps {
  snapshotDates: string[];
  lookupForm: LookupFormState;
  lookupLoading: boolean;
  lookupError: string | null;
  lookupResult: PricingCatalogResponse | null;
  onLookupFormPatch: (patch: Partial<LookupFormState>) => void;
  onRunLookup: () => void;
  quoteForm: QuoteFormState;
  quoteLoading: boolean;
  quoteError: string | null;
  quoteResult: PricingQuoteResponse | null;
  onQuoteFormPatch: (patch: Partial<QuoteFormState>) => void;
  onRunQuote: () => void;
}

export function renderPreviewTab(props: PreviewTabProps): TemplateResult {
  const {
    snapshotDates,
    lookupForm,
    lookupLoading,
    lookupError,
    lookupResult,
    onLookupFormPatch,
    onRunLookup,
    quoteForm,
    quoteLoading,
    quoteError,
    quoteResult,
    onQuoteFormPatch,
    onRunQuote,
  } = props;
  const res = lookupResult?.resolution;
  const q = quoteResult;

  return html`
    <div class="preview-grid">
      <div class="card" data-testid="pricing-lookup-panel">
        <h3 class="card-title">
          <sl-icon name="search"></sl-icon>
          Lookup Model
        </h3>
        <p class="card-subtitle">
          Inspect how a raw model identifier resolves against embedded snapshots
          ${snapshotDates.length > 0 ? `(${snapshotDates.join(', ')})` : ''}, operator overrides,
          and aliases.
        </p>

        <div class="form-grid">
          <sl-input
            class="form-full"
            size="small"
            label="Model identifier"
            placeholder="e.g. claude-sonnet-4-6 or anthropic/claude-sonnet-4-6"
            data-testid="pricing-lookup-model-input"
            .value=${lookupForm.model}
            @sl-input=${(e: Event) => {
              onLookupFormPatch({ model: (e.target as HTMLInputElement).value });
            }}
          ></sl-input>

          <sl-select
            size="small"
            label="Service tier"
            data-testid="pricing-lookup-tier-select"
            .value=${lookupForm.serviceTier}
            @sl-change=${(e: Event) => {
              onLookupFormPatch({ serviceTier: (e.target as HTMLSelectElement).value });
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
            .value=${lookupForm.contextInputTotal}
            @sl-input=${(e: Event) => {
              onLookupFormPatch({ contextInputTotal: (e.target as HTMLInputElement).value });
            }}
          ></sl-input>

          <sl-input
            class="form-full"
            size="small"
            label="At timestamp (optional RFC3339)"
            placeholder="Defaults to now (UTC)"
            .value=${lookupForm.at}
            @sl-input=${(e: Event) => {
              onLookupFormPatch({ at: (e.target as HTMLInputElement).value });
            }}
          ></sl-input>
        </div>

        <div class="form-actions">
          <sl-button
            variant="primary"
            size="small"
            ?loading=${lookupLoading}
            data-testid="pricing-lookup-submit-btn"
            @click=${onRunLookup}
          >
            <sl-icon slot="prefix" name="search"></sl-icon>
            Lookup
          </sl-button>
        </div>

        ${lookupError
          ? html`
              <sl-alert variant="danger" open style="margin-top: 0.75rem;">
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${lookupError}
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
                ${res.row ? renderPriceRowSummary(res.row) : nothing}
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
            .value=${quoteForm.model}
            @sl-input=${(e: Event) => {
              onQuoteFormPatch({ model: (e.target as HTMLInputElement).value });
            }}
          ></sl-input>

          <sl-select
            size="small"
            label="Service tier"
            .value=${quoteForm.serviceTier}
            @sl-change=${(e: Event) => {
              onQuoteFormPatch({ serviceTier: (e.target as HTMLSelectElement).value });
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
            .value=${quoteForm.calls}
            @sl-input=${(e: Event) => {
              onQuoteFormPatch({ calls: (e.target as HTMLInputElement).value });
            }}
          ></sl-input>

          <sl-input
            size="small"
            label="Input tokens"
            type="number"
            min="0"
            .value=${quoteForm.inputTokens}
            @sl-input=${(e: Event) => {
              onQuoteFormPatch({ inputTokens: (e.target as HTMLInputElement).value });
            }}
          ></sl-input>

          <sl-input
            size="small"
            label="Output tokens"
            type="number"
            min="0"
            .value=${quoteForm.outputTokens}
            @sl-input=${(e: Event) => {
              onQuoteFormPatch({ outputTokens: (e.target as HTMLInputElement).value });
            }}
          ></sl-input>

          <sl-input
            size="small"
            label="Cache read tokens"
            type="number"
            min="0"
            .value=${quoteForm.cacheReadTokens}
            @sl-input=${(e: Event) => {
              onQuoteFormPatch({ cacheReadTokens: (e.target as HTMLInputElement).value });
            }}
          ></sl-input>

          <sl-input
            size="small"
            label="Cache write tokens (total)"
            type="number"
            min="0"
            data-testid="pricing-quote-cache-write-input"
            .value=${quoteForm.cacheWriteTokens}
            @sl-input=${(e: Event) => {
              onQuoteFormPatch({ cacheWriteTokens: (e.target as HTMLInputElement).value });
            }}
          ></sl-input>

          <sl-input
            size="small"
            label="Cache write 1h tokens"
            type="number"
            min="0"
            data-testid="pricing-quote-cache-write-1h-input"
            .value=${quoteForm.cacheWrite1hTokens}
            @sl-input=${(e: Event) => {
              onQuoteFormPatch({ cacheWrite1hTokens: (e.target as HTMLInputElement).value });
            }}
          ></sl-input>

          <sl-input
            size="small"
            label="Context input tokens (optional)"
            type="number"
            min="0"
            placeholder="e.g. 250000"
            data-testid="pricing-quote-context-input"
            .value=${quoteForm.contextInputTotal}
            @sl-input=${(e: Event) => {
              onQuoteFormPatch({ contextInputTotal: (e.target as HTMLInputElement).value });
            }}
          ></sl-input>
        </div>

        <div class="form-actions">
          <sl-button
            variant="primary"
            size="small"
            ?loading=${quoteLoading}
            data-testid="pricing-quote-submit-btn"
            @click=${onRunQuote}
          >
            <sl-icon slot="prefix" name="calculator"></sl-icon>
            Estimate Cost
          </sl-button>
        </div>

        ${quoteError
          ? html`
              <sl-alert variant="danger" open style="margin-top: 0.75rem;">
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${quoteError}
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
