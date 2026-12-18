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

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property } from 'lit/decorators.js';

import { validateK8sRuntimeFieldsAt } from '../../shared/k8s-placement.js';

export type SaMappingRow = [string, string];

export interface SaMappingsChangeDetail {
  rows: SaMappingRow[];
  mappings: Record<string, string>;
  valid: boolean;
  errors: string[];
}

const MAX_SA_MAPPINGS = 256;

/** Converts a stored mappings record into sorted editor rows. */
export function mappingsToRows(mappings: Record<string, string> | undefined): SaMappingRow[] {
  return Object.keys(mappings ?? {})
    .sort()
    .map((k) => [k, mappings?.[k] ?? ''] as SaMappingRow);
}

/** Converts editor rows into a mappings record, omitting completely blank rows. */
export function rowsToMappings(rows: SaMappingRow[]): Record<string, string> {
  const out: Record<string, string> = {};
  for (const [k, v] of rows) {
    if (k === '' && v === '') continue;
    if (k !== '') out[k] = v;
  }
  return out;
}

/**
 * Validates key/value GSA -> KSA mapping rows, reusing
 * validateK8sRuntimeFieldsAt so the UI mirrors the Hub's
 * config.ValidateKubernetesServiceAccountMappings rules plus row-level
 * duplicate-key and empty-key-with-value checks.
 */
export function validateK8sSaMappingRows(rows: SaMappingRow[]): string[] {
  const errors: string[] = [];
  const seen = new Set<string>();
  let hasEmptyKeyWithValue = false;
  let hasDuplicateKey = false;
  const map: Record<string, string> = {};

  for (const [k, v] of rows) {
    if (k === '' && v === '') continue;
    if (k === '' && v !== '') {
      hasEmptyKeyWithValue = true;
      continue;
    }
    if (seen.has(k)) {
      hasDuplicateKey = true;
    } else {
      seen.add(k);
      map[k] = v;
    }
  }

  if (hasEmptyKeyWithValue) {
    errors.push('a row has a value but no key');
  }
  if (hasDuplicateKey) {
    errors.push('the same key appears twice');
  }
  if (seen.size > MAX_SA_MAPPINGS) {
    errors.push(`at most ${MAX_SA_MAPPINGS} mappings are allowed`);
  }

  for (const issue of validateK8sRuntimeFieldsAt('broker.settings', {
    kubernetes_service_account_mappings: map,
  })) {
    errors.push(issue.message);
  }

  return errors;
}

@customElement('scion-k8s-sa-mappings-editor')
export class ScionK8sSaMappingsEditor extends LitElement {
  @property({ type: Array })
  rows: SaMappingRow[] = [];

  @property({ type: Boolean })
  readOnly = false;

  @property({ type: Boolean })
  disabled = false;

  static override styles = css`
    :host {
      display: block;
    }

    .sa-rows {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      margin: 0.75rem 0;
    }

    .sa-row {
      display: grid;
      grid-template-columns: 1fr 1fr auto;
      gap: 0.5rem;
      align-items: center;
    }

    .sa-row.readonly {
      grid-template-columns: 1fr 1fr;
    }

    .sa-add {
      align-self: flex-start;
      margin-top: 0.25rem;
    }

    .empty-note {
      font-size: 0.8125rem;
      color: var(--scion-text-muted, #64748b);
      margin: 0.25rem 0 0.5rem;
    }

    .validation-errors {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
      margin: 0.5rem 0;
    }

    .field-error {
      font-size: 0.8125rem;
      color: var(--sl-color-danger-600, #dc2626);
    }
  `;

  private emitChange(nextRows: SaMappingRow[]): void {
    const errors = validateK8sSaMappingRows(nextRows);
    this.dispatchEvent(
      new CustomEvent<SaMappingsChangeDetail>('sa-mappings-change', {
        detail: {
          rows: nextRows,
          mappings: rowsToMappings(nextRows),
          valid: errors.length === 0,
          errors,
        },
        bubbles: true,
        composed: true,
      })
    );
  }

  private updateRow(index: number, col: 0 | 1, value: string): void {
    const next = this.rows.map((r) => [...r] as SaMappingRow);
    next[index][col] = value;
    this.rows = next;
    this.emitChange(next);
  }

  private removeRow(index: number): void {
    const next = this.rows.filter((_, i) => i !== index);
    this.rows = next;
    this.emitChange(next);
  }

  private addRow(): void {
    const next = [...this.rows.map((r) => [...r] as SaMappingRow), ['', ''] as SaMappingRow];
    this.rows = next;
    this.emitChange(next);
  }

  override render() {
    const isDisabled = this.readOnly || this.disabled;
    const errors = this.readOnly ? [] : validateK8sSaMappingRows(this.rows);

    return html`
      <div class="sa-rows" data-k8s-field="kubernetes_service_account_mappings">
        ${this.rows.length === 0 && this.readOnly
          ? html`<p class="empty-note">No Hub-managed mappings configured.</p>`
          : nothing}
        ${this.rows.map(
          ([k, v], i) => html`
            <div class="sa-row ${this.readOnly ? 'readonly' : ''}">
              <sl-input
                class="sa-mapping-key"
                size="small"
                .value=${k}
                placeholder="name@project.iam.gserviceaccount.com"
                ?disabled=${isDisabled}
                @sl-input=${(e: Event) =>
                  this.updateRow(i, 0, (e.target as HTMLInputElement).value)}
              ></sl-input>
              <sl-input
                class="sa-mapping-value"
                size="small"
                .value=${v}
                placeholder="Kubernetes ServiceAccount"
                ?disabled=${isDisabled}
                @sl-input=${(e: Event) =>
                  this.updateRow(i, 1, (e.target as HTMLInputElement).value)}
              ></sl-input>
              ${!this.readOnly
                ? html`<sl-icon-button
                    class="sa-mapping-remove"
                    name="trash"
                    label="Remove mapping"
                    ?disabled=${this.disabled}
                    @click=${() => this.removeRow(i)}
                  ></sl-icon-button>`
                : nothing}
            </div>
          `
        )}
        ${!this.readOnly
          ? html`<sl-button
              class="sa-add"
              size="small"
              variant="default"
              ?disabled=${this.disabled}
              @click=${() => this.addRow()}
            >
              <sl-icon slot="prefix" name="plus-lg"></sl-icon>
              Add mapping
            </sl-button>`
          : nothing}
      </div>
      ${errors.length > 0
        ? html`<div class="validation-errors">
            ${errors.map(
              (msg) => html`<span class="field-error" data-sa-mapping-error>${msg}</span>`
            )}
          </div>`
        : nothing}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-k8s-sa-mappings-editor': ScionK8sSaMappingsEditor;
  }
}
