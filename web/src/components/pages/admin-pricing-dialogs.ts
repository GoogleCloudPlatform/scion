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
 * Dialog forms, validation/payload builders, and modal renderers for
 * operator pricing overrides and model aliases on `/admin/pricing`.
 */

import { html, nothing, type TemplateResult } from 'lit';

import type {
  PricingAlias,
  PricingAliasRequest,
  PricingOverride,
  PricingOverrideRequest,
} from '../../shared/types.js';

export interface OverrideFormState {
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

export interface AliasFormState {
  alias: string;
  modelKey: string;
  notes: string;
}

export function optionalString(raw: string): string | undefined {
  const trimmed = raw.trim();
  return trimmed === '' ? undefined : trimmed;
}

export function formatIfMatch(updatedAt: string | undefined): string | null {
  const trimmed = (updatedAt || '').trim();
  if (!trimmed || Number.isNaN(Date.parse(trimmed))) {
    return null;
  }
  return `"${trimmed}"`;
}

function defaultEffectiveFromUtc(): string {
  const now = new Date();
  now.setMilliseconds(0);
  return now.toISOString().replace(/\.\d{3}Z$/, 'Z');
}

export function emptyOverrideForm(): OverrideFormState {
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

export function overrideToFormState(ov: PricingOverride): OverrideFormState {
  return {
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
}

export function emptyAliasForm(): AliasFormState {
  return {
    alias: '',
    modelKey: '',
    notes: '',
  };
}

export function aliasToFormState(al: PricingAlias): AliasFormState {
  return {
    alias: al.alias,
    modelKey: al.model_key,
    notes: al.notes ?? '',
  };
}

export function buildOverrideRequest(
  f: OverrideFormState
): { ok: true; payload: PricingOverrideRequest } | { ok: false; error: string } {
  const modelKey = f.modelKey.trim();
  const provider = f.provider.trim();
  const effectiveFrom = f.effectiveFrom.trim();
  const inputPer1M = f.inputPer1M.trim();
  const outputPer1M = f.outputPer1M.trim();

  if (!modelKey) {
    return { ok: false, error: 'Model key is required.' };
  }
  if (!provider) {
    return { ok: false, error: 'Provider is required.' };
  }
  if (!effectiveFrom) {
    return { ok: false, error: 'Effective From timestamp (RFC3339 UTC) is required.' };
  }
  if (!inputPer1M || !outputPer1M) {
    return { ok: false, error: 'Input and output rates per 1M tokens are required.' };
  }

  const threshold = Number(f.contextTierThresholdTokens.trim() || '0');
  if (!Number.isInteger(threshold) || threshold < 0) {
    return { ok: false, error: 'Context tier threshold must be a non-negative integer.' };
  }

  const priority = Number(f.priority.trim() || '100');
  if (!Number.isInteger(priority) || priority < 100) {
    return { ok: false, error: 'Priority must be an integer >= 100.' };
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

  return { ok: true, payload };
}

export function buildAliasRequest(
  f: AliasFormState
): { ok: true; payload: PricingAliasRequest } | { ok: false; error: string } {
  const alias = f.alias.trim();
  const modelKey = f.modelKey.trim();
  if (!alias) {
    return { ok: false, error: 'Alias name is required.' };
  }
  if (!modelKey) {
    return { ok: false, error: 'Target model key is required.' };
  }

  const payload: PricingAliasRequest = {
    alias,
    model_key: modelKey,
  };
  const notes = optionalString(f.notes);
  if (notes !== undefined) {
    payload.notes = notes;
  }

  return { ok: true, payload };
}

export interface OverrideDialogProps {
  open: boolean;
  isEdit: boolean;
  form: OverrideFormState;
  error: string | null;
  conflict: boolean;
  saving: boolean;
  onFormPatch: (patch: Partial<OverrideFormState>) => void;
  onClose: () => void;
  onSave: () => void;
}

export function renderOverrideDialog(props: OverrideDialogProps): TemplateResult {
  const { open, isEdit, form, error, conflict, saving, onFormPatch, onClose, onSave } = props;
  return html`
    <sl-dialog
      label=${isEdit ? 'Edit Pricing Override' : 'Add Pricing Override'}
      ?open=${open}
      data-testid="pricing-override-dialog"
      @sl-request-close=${(e: Event) => {
        if (e.target !== e.currentTarget) return;
        if (saving) {
          e.preventDefault();
          return;
        }
        onClose();
      }}
    >
      <p class="dialog-note">
        Changes apply prospectively to usage recorded after saving; previously recorded usage is not
        repriced.
      </p>

      ${error
        ? html`
            <sl-alert
              variant=${conflict ? 'warning' : 'danger'}
              open
              class="dialog-alert"
              data-testid=${conflict
                ? 'pricing-override-conflict-alert'
                : 'pricing-override-error-alert'}
            >
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              ${error}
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
          .value=${form.modelKey}
          @sl-input=${(e: Event) => {
            onFormPatch({ modelKey: (e.target as HTMLInputElement).value });
          }}
        ></sl-input>

        <sl-input
          size="small"
          label="Provider"
          help-text="e.g. anthropic, google, openai"
          required
          data-testid="override-provider-input"
          .value=${form.provider}
          @sl-input=${(e: Event) => {
            onFormPatch({ provider: (e.target as HTMLInputElement).value });
          }}
        ></sl-input>

        <sl-select
          size="small"
          label="Service tier"
          data-testid="override-service-tier-select"
          .value=${form.serviceTier}
          @sl-change=${(e: Event) => {
            onFormPatch({ serviceTier: (e.target as HTMLSelectElement).value });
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
          .value=${form.priority}
          @sl-input=${(e: Event) => {
            onFormPatch({ priority: (e.target as HTMLInputElement).value });
          }}
        ></sl-input>

        <sl-input
          size="small"
          label="Effective from (RFC3339 UTC)"
          placeholder="2026-12-03T00:00:00Z"
          required
          data-testid="override-effective-from-input"
          .value=${form.effectiveFrom}
          @sl-input=${(e: Event) => {
            onFormPatch({ effectiveFrom: (e.target as HTMLInputElement).value });
          }}
        ></sl-input>

        <sl-input
          size="small"
          label="Effective to (optional, exclusive)"
          placeholder="Leave blank for open-ended"
          data-testid="override-effective-to-input"
          .value=${form.effectiveTo}
          @sl-input=${(e: Event) => {
            onFormPatch({ effectiveTo: (e.target as HTMLInputElement).value });
          }}
        ></sl-input>

        <sl-input
          size="small"
          label="Input rate ($ / 1M tokens)"
          placeholder="e.g. 3.00"
          required
          data-testid="override-input-rate-input"
          .value=${form.inputPer1M}
          @sl-input=${(e: Event) => {
            onFormPatch({ inputPer1M: (e.target as HTMLInputElement).value });
          }}
        ></sl-input>

        <sl-input
          size="small"
          label="Output rate ($ / 1M tokens)"
          placeholder="e.g. 15.00"
          required
          data-testid="override-output-rate-input"
          .value=${form.outputPer1M}
          @sl-input=${(e: Event) => {
            onFormPatch({ outputPer1M: (e.target as HTMLInputElement).value });
          }}
        ></sl-input>

        <sl-input
          size="small"
          label="Cache read ($ / 1M, optional)"
          placeholder="e.g. 0.30"
          .value=${form.cacheReadPer1M}
          @sl-input=${(e: Event) => {
            onFormPatch({ cacheReadPer1M: (e.target as HTMLInputElement).value });
          }}
        ></sl-input>

        <sl-input
          size="small"
          label="Cache write 5m ($ / 1M, optional)"
          placeholder="e.g. 3.75"
          .value=${form.cacheWrite5mPer1M}
          @sl-input=${(e: Event) => {
            onFormPatch({ cacheWrite5mPer1M: (e.target as HTMLInputElement).value });
          }}
        ></sl-input>

        <sl-input
          size="small"
          label="Cache write 1h ($ / 1M, optional)"
          placeholder="e.g. 6.00"
          .value=${form.cacheWrite1hPer1M}
          @sl-input=${(e: Event) => {
            onFormPatch({ cacheWrite1hPer1M: (e.target as HTMLInputElement).value });
          }}
        ></sl-input>

        <sl-input
          size="small"
          label="Context threshold tokens (>= 0)"
          type="number"
          min="0"
          .value=${form.contextTierThresholdTokens}
          @sl-input=${(e: Event) => {
            onFormPatch({ contextTierThresholdTokens: (e.target as HTMLInputElement).value });
          }}
        ></sl-input>

        <sl-input
          size="small"
          label="Speed multiplier (optional, > 0)"
          placeholder="e.g. 1.0"
          .value=${form.speedMultiplier}
          @sl-input=${(e: Event) => {
            onFormPatch({ speedMultiplier: (e.target as HTMLInputElement).value });
          }}
        ></sl-input>

        <sl-input
          size="small"
          label="Notes (optional)"
          placeholder="Contract or negotiated rate reference"
          .value=${form.notes}
          @sl-input=${(e: Event) => {
            onFormPatch({ notes: (e.target as HTMLInputElement).value });
          }}
        ></sl-input>
      </div>

      <div slot="footer" style="display: flex; justify-content: flex-end; gap: 0.5rem;">
        <sl-button variant="default" size="small" ?disabled=${saving} @click=${onClose}>
          Cancel
        </sl-button>
        <sl-button
          variant="primary"
          size="small"
          ?loading=${saving}
          ?disabled=${conflict}
          data-testid="pricing-override-save-btn"
          @click=${onSave}
        >
          ${isEdit ? 'Save Changes' : 'Create Override'}
        </sl-button>
      </div>
    </sl-dialog>
  `;
}

export interface DeleteOverrideDialogProps {
  override: PricingOverride | null;
  error: string | null;
  conflict: boolean;
  busy: boolean;
  onClose: () => void;
  onConfirm: () => void;
}

export function renderDeleteOverrideDialog(props: DeleteOverrideDialogProps): TemplateResult {
  const { override: ov, error, conflict, busy, onClose, onConfirm } = props;
  return html`
    <sl-dialog
      label="Delete Pricing Override"
      ?open=${Boolean(ov)}
      data-testid="pricing-delete-override-dialog"
      @sl-request-close=${(e: Event) => {
        if (e.target !== e.currentTarget) return;
        if (busy) {
          e.preventDefault();
          return;
        }
        onClose();
      }}
    >
      ${error
        ? html`
            <sl-alert
              variant=${conflict ? 'warning' : 'danger'}
              open
              class="dialog-alert"
              data-testid="pricing-delete-override-error"
            >
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              ${error}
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
        <sl-button variant="default" size="small" ?disabled=${busy} @click=${onClose}>
          Cancel
        </sl-button>
        <sl-button
          variant="danger"
          size="small"
          ?loading=${busy}
          ?disabled=${conflict}
          data-testid="pricing-confirm-delete-override-btn"
          @click=${onConfirm}
        >
          Delete Override
        </sl-button>
      </div>
    </sl-dialog>
  `;
}

export interface AliasDialogProps {
  open: boolean;
  isEdit: boolean;
  form: AliasFormState;
  error: string | null;
  conflict: boolean;
  saving: boolean;
  onFormPatch: (patch: Partial<AliasFormState>) => void;
  onClose: () => void;
  onSave: () => void;
}

export function renderAliasDialog(props: AliasDialogProps): TemplateResult {
  const { open, isEdit, form, error, conflict, saving, onFormPatch, onClose, onSave } = props;
  return html`
    <sl-dialog
      label=${isEdit ? 'Edit Model Alias' : 'Add Model Alias'}
      ?open=${open}
      data-testid="pricing-alias-dialog"
      @sl-request-close=${(e: Event) => {
        if (e.target !== e.currentTarget) return;
        if (saving) {
          e.preventDefault();
          return;
        }
        onClose();
      }}
    >
      <p class="dialog-note">
        Aliases map an unrecognized model identifier to a known catalog or override model key.
        Changes apply to usage recorded after saving.
      </p>

      ${error
        ? html`
            <sl-alert
              variant=${conflict ? 'warning' : 'danger'}
              open
              class="dialog-alert"
              data-testid=${conflict ? 'pricing-alias-conflict-alert' : 'pricing-alias-error-alert'}
            >
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              ${error}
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
          .value=${form.alias}
          @sl-input=${(e: Event) => {
            onFormPatch({ alias: (e.target as HTMLInputElement).value });
          }}
        ></sl-input>

        <sl-input
          class="form-full"
          size="small"
          label="Target model key"
          help-text="Must exist in the catalog or an operator override (no alias chains)"
          required
          data-testid="alias-target-input"
          .value=${form.modelKey}
          @sl-input=${(e: Event) => {
            onFormPatch({ modelKey: (e.target as HTMLInputElement).value });
          }}
        ></sl-input>

        <sl-input
          class="form-full"
          size="small"
          label="Notes (optional)"
          placeholder="Reason for alias mapping"
          .value=${form.notes}
          @sl-input=${(e: Event) => {
            onFormPatch({ notes: (e.target as HTMLInputElement).value });
          }}
        ></sl-input>
      </div>

      <div slot="footer" style="display: flex; justify-content: flex-end; gap: 0.5rem;">
        <sl-button variant="default" size="small" ?disabled=${saving} @click=${onClose}>
          Cancel
        </sl-button>
        <sl-button
          variant="primary"
          size="small"
          ?loading=${saving}
          ?disabled=${conflict}
          data-testid="pricing-alias-save-btn"
          @click=${onSave}
        >
          ${isEdit ? 'Save Changes' : 'Create Alias'}
        </sl-button>
      </div>
    </sl-dialog>
  `;
}

export interface DeleteAliasDialogProps {
  alias: PricingAlias | null;
  error: string | null;
  conflict: boolean;
  busy: boolean;
  onClose: () => void;
  onConfirm: () => void;
}

export function renderDeleteAliasDialog(props: DeleteAliasDialogProps): TemplateResult {
  const { alias: al, error, conflict, busy, onClose, onConfirm } = props;
  return html`
    <sl-dialog
      label="Delete Model Alias"
      ?open=${Boolean(al)}
      data-testid="pricing-delete-alias-dialog"
      @sl-request-close=${(e: Event) => {
        if (e.target !== e.currentTarget) return;
        if (busy) {
          e.preventDefault();
          return;
        }
        onClose();
      }}
    >
      ${error
        ? html`
            <sl-alert
              variant=${conflict ? 'warning' : 'danger'}
              open
              class="dialog-alert"
              data-testid="pricing-delete-alias-error"
            >
              <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
              ${error}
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
        <sl-button variant="default" size="small" ?disabled=${busy} @click=${onClose}>
          Cancel
        </sl-button>
        <sl-button
          variant="danger"
          size="small"
          ?loading=${busy}
          ?disabled=${conflict}
          data-testid="pricing-confirm-delete-alias-btn"
          @click=${onConfirm}
        >
          Delete Alias
        </sl-button>
      </div>
    </sl-dialog>
  `;
}
