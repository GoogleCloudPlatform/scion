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
 * Pricing configuration export/import parsing helpers, diff section renderer,
 * and import dialog renderer for `/admin/pricing`.
 */

import { html, nothing, type TemplateResult } from 'lit';

import type {
  PricingImportDiffSection,
  PricingImportProblem,
  PricingImportResponse,
} from '../../shared/types.js';

export const MAX_PRICING_CONFIG_BYTES = 2 * 1024 * 1024; // 2 MiB (matches pkg/pricing.MaxConfigDocumentBytes)

export type ImportPreviewSnapshot = Readonly<{
  body: string;
  ifMatch: string;
  diff: PricingImportResponse;
}>;

export function parseSourceHubRevision(rawJson: string): number | null {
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

export function parseImportValidationError(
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

export function isTruncationProblem(p: PricingImportProblem): boolean {
  return (
    p.location === '' && /additional problem\(s\) omitted|limit of \d+ reached/i.test(p.message)
  );
}

export function parseRevisionFromEtag(etag: string | null): number | null {
  if (!etag) return null;
  const trimmed = etag.trim().replace(/^"|"$/g, '');
  const match = /^rev-(\d+)$/.exec(trimmed);
  if (!match) return null;
  const rev = Number.parseInt(match[1], 10);
  return Number.isSafeInteger(rev) && rev >= 0 ? rev : null;
}

export function formatConfigRevisionEtag(rev: number): string {
  return `"rev-${rev}"`;
}

export function collectZeroRateKeys(diff: PricingImportResponse['diff']): string[] {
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

export function renderImportDiffSection(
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
                      <li class="import-diff-key-changed" data-testid="pricing-import-changed-row">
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

export interface ImportDialogProps {
  open: boolean;
  pricingRevision: number;
  expectedRevision: number;
  fileName: string;
  rawBody: string;
  previewLoading: boolean;
  applying: boolean;
  previewedSnapshot: ImportPreviewSnapshot | null;
  problems: PricingImportProblem[];
  error: string | null;
  conflict: boolean;
  tooLarge: boolean;
  onClose: () => void;
  onFileSelected: (e: Event) => void;
  onUseCurrentRevision: () => void;
  onApply: () => void;
}

export function renderImportDialog(props: ImportDialogProps): TemplateResult | typeof nothing {
  const {
    open,
    pricingRevision,
    expectedRevision,
    fileName,
    rawBody,
    previewLoading,
    applying,
    previewedSnapshot,
    problems,
    error,
    conflict,
    tooLarge,
    onClose,
    onFileSelected,
    onUseCurrentRevision,
    onApply,
  } = props;
  if (!open) return nothing;

  const displayedIfMatch = previewedSnapshot?.ifMatch ?? formatConfigRevisionEtag(expectedRevision);
  const canApply =
    Boolean(previewedSnapshot) &&
    !previewLoading &&
    !applying &&
    !conflict &&
    !tooLarge &&
    !error &&
    problems.length === 0;

  return html`
    <sl-dialog
      label="Import Pricing Configuration"
      open
      data-testid="pricing-import-dialog"
      @sl-hide=${(e: Event) => {
        if (e.target !== e.currentTarget) return;
        onClose();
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
          @change=${onFileSelected}
        />
        ${fileName
          ? html`<div class="import-file-meta">
              Selected: <strong>${fileName}</strong> · CAS If-Match:
              <span class="mono">${displayedIfMatch}</span>
            </div>`
          : html`<div class="import-file-meta">
              Choose a <code>scion.pricing-config</code> v1 JSON file to run a dry-run diff preview
              before applying.
            </div>`}
      </div>

      ${previewLoading
        ? html`
            <div class="loading-state" data-testid="pricing-import-loading">
              <sl-spinner></sl-spinner>
              <span>Validating and computing diff…</span>
            </div>
          `
        : nothing}
      ${tooLarge
        ? html`
            <sl-alert
              variant="danger"
              open
              style="margin-bottom: 1rem;"
              data-testid="pricing-import-too-large"
            >
              <sl-icon slot="icon" name="exclamation-octagon"></sl-icon>
              <strong>File too large (413):</strong> ${error}
            </sl-alert>
          `
        : nothing}
      ${conflict
        ? html`
            <sl-alert
              variant="warning"
              open
              style="margin-bottom: 1rem;"
              data-testid="pricing-import-conflict"
            >
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              <div><strong>Revision conflict (412):</strong> ${error}</div>
              ${rawBody && !previewLoading
                ? html`
                    <div class="import-conflict-actions">
                      <sl-button
                        size="small"
                        variant="warning"
                        data-testid="pricing-import-use-current-rev-btn"
                        @click=${onUseCurrentRevision}
                      >
                        Re-preview against current Rev #${pricingRevision}
                      </sl-button>
                    </div>
                  `
                : nothing}
            </sl-alert>
          `
        : nothing}
      ${!tooLarge && !conflict && error
        ? html`
            <sl-alert
              variant="danger"
              open
              style="margin-bottom: 1rem;"
              data-testid="pricing-import-error"
            >
              <sl-icon slot="icon" name="exclamation-octagon"></sl-icon>
              <div>${error}</div>
              ${problems.length > 0
                ? html`
                    <ul class="import-problems-list" data-testid="pricing-import-problems">
                      ${problems.map((p) =>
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
      ${previewedSnapshot
        ? (() => {
            const previewDiff = previewedSnapshot.diff;
            const zeroRateKeys = collectZeroRateKeys(previewDiff.diff);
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
                          <span class="mono import-zero-rate-keys">${zeroRateKeys.join(', ')}</span>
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
                ${renderImportDiffSection('Overrides', previewDiff.diff.overrides)}
                ${renderImportDiffSection('Aliases', previewDiff.diff.aliases)}
              </div>
            `;
          })()
        : nothing}

      <sl-button
        slot="footer"
        variant="primary"
        ?loading=${applying}
        ?disabled=${!canApply}
        data-testid="pricing-import-apply-btn"
        @click=${onApply}
      >
        Apply Import
      </sl-button>
      <sl-button slot="footer" @click=${onClose}>Cancel</sl-button>
    </sl-dialog>
  `;
}
