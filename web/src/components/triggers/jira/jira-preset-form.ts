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
 * Jira preset form-authoring pane rendered inside the shared Rules create/edit
 * dialog via `registerFormAuthoring('jira', ...)`.
 *
 * Consumes the neutral `GET /api/v1/trigger-presets?source=jira` and
 * `POST /api/v1/trigger-presets/compile` APIs. Emits `FormAuthoringOutput`
 * via `onFormChange` ONLY on genuine user or compile changes (never
 * unconditionally from `render()`).
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch, extractApiError } from '../../../client/api.js';
import type { FormAuthoringOutput, FormAuthoringSubject } from '../source-extensions.js';
import {
  parseJiraPresetCompileErrors,
  type JiraCompiledTriggerPreset,
  type JiraPresetFieldSchema,
  type JiraTriggerPresetSchema,
} from './types.js';

function isInitialPresetForm(
  raw: unknown
): raw is { preset: string; version?: number; fields?: Record<string, unknown> } {
  if (!raw || typeof raw !== 'object') return false;
  const obj = raw as Record<string, unknown>;
  return typeof obj['preset'] === 'string' && obj['preset'].length > 0;
}

@customElement('scion-jira-preset-form')
export class ScionJiraPresetForm extends LitElement {
  @property({ type: String })
  projectId = '';

  @property({ type: String })
  presetId = '';

  @property({ attribute: false })
  initialForm: unknown = undefined;

  @property({ attribute: false })
  onFormChange?: (output: FormAuthoringOutput) => void;

  /** Debounce delay (ms) before calling `/api/v1/trigger-presets/compile`. */
  @property({ type: Number })
  compileDebounceMs = 200;

  @state() private loading = true;
  @state() private loadError: string | null = null;
  @state() private presets: JiraTriggerPresetSchema[] = [];
  @state() private selectedPresetId = '';
  @state() private fieldValues: Record<string, unknown> = {};
  @state() private compiling = false;
  @state() private compileErrors: string[] = [];
  @state() private fieldErrors: Record<string, string> = {};

  private loadSeq = 0;
  private compileSeq = 0;
  private compileTimer: ReturnType<typeof setTimeout> | null = null;
  private initializedFromProps = false;
  private lastEmittedForm: unknown = null;

  static override styles = css`
    :host {
      display: block;
    }

    .form-stack {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
    }

    .preset-description {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      margin: 0;
    }

    .field-error {
      font-size: 0.75rem;
      color: var(--sl-color-danger-600);
      margin-top: 0.25rem;
    }

    .loading-row {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      padding: 0.5rem 0;
    }

    .empty-notice {
      font-size: 0.8125rem;
      color: var(--scion-text-muted);
      padding: 0.75rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
    }
  `;

  override connectedCallback(): void {
    super.connectedCallback();
    void this.loadPresets();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    if (this.compileTimer !== null) {
      clearTimeout(this.compileTimer);
      this.compileTimer = null;
    }
  }

  override updated(changed: Map<string, unknown>): void {
    if (this.presets.length === 0) return;

    if (changed.has('initialForm') && this.initialForm !== this.lastEmittedForm) {
      this.initializedFromProps = true;
      const initial = isInitialPresetForm(this.initialForm) ? this.initialForm : null;
      if (initial && this.presets.some((p) => p.id === initial.preset)) {
        this.selectPreset(initial.preset, true, initial.fields);
        return;
      }
      const targetId =
        (this.presetId && this.presets.some((p) => p.id === this.presetId) ? this.presetId : '') ||
        this.presets[0].id;
      this.selectPreset(targetId, true);
      return;
    }

    if (changed.has('presetId') && !isInitialPresetForm(this.initialForm)) {
      if (this.presetId && this.presets.some((p) => p.id === this.presetId)) {
        this.selectPreset(this.presetId, true);
        return;
      }
    }

    if (changed.has('projectId') && this.selectedPreset) {
      void this.compilePreset();
    }
  }

  private emitFormChange(output: FormAuthoringOutput): void {
    this.lastEmittedForm = output.form;
    this.onFormChange?.(output);
  }

  private get selectedPreset(): JiraTriggerPresetSchema | undefined {
    return this.presets.find((p) => p.id === this.selectedPresetId);
  }

  private async loadPresets(): Promise<void> {
    const seq = ++this.loadSeq;
    this.loading = true;
    this.loadError = null;
    try {
      const res = await apiFetch('/api/v1/trigger-presets?source=jira', {
        suppressAccessDeniedToast: true,
      });
      if (seq !== this.loadSeq || !this.isConnected) return;
      if (res.status === 404) {
        this.presets = [];
        this.loading = false;
        this.emitFormChange({
          types: [],
          rules: [],
          form: null,
          valid: false,
          errors: ['No Jira presets available'],
        });
        return;
      }
      if (!res.ok) {
        this.loadError = await extractApiError(res, 'Failed to load Jira presets');
        this.loading = false;
        this.emitFormChange({
          types: [],
          rules: [],
          form: null,
          valid: false,
          errors: [this.loadError],
        });
        return;
      }
      const data = (await res.json()) as unknown;
      if (seq !== this.loadSeq || !this.isConnected) return;
      this.presets = Array.isArray(data) ? (data as JiraTriggerPresetSchema[]) : [];
      this.loading = false;

      if (this.presets.length === 0) {
        this.emitFormChange({
          types: [],
          rules: [],
          form: null,
          valid: false,
          errors: ['No Jira presets available'],
        });
        return;
      }

      if (!this.initializedFromProps) {
        this.initializedFromProps = true;
        const initial = isInitialPresetForm(this.initialForm) ? this.initialForm : null;
        const targetId =
          (initial && this.presets.some((p) => p.id === initial.preset) ? initial.preset : '') ||
          (this.presetId && this.presets.some((p) => p.id === this.presetId)
            ? this.presetId
            : '') ||
          this.presets[0].id;
        this.selectPreset(targetId, true, initial?.fields);
      }
    } catch {
      if (seq !== this.loadSeq || !this.isConnected) return;
      this.loadError = 'Failed to load Jira presets';
      this.loading = false;
      this.emitFormChange({
        types: [],
        rules: [],
        form: null,
        valid: false,
        errors: [this.loadError],
      });
    }
  }

  private selectPreset(
    presetId: string,
    immediateCompile: boolean,
    initialFields?: Record<string, unknown>
  ): void {
    const schema = this.presets.find((p) => p.id === presetId);
    this.selectedPresetId = presetId;
    this.compileErrors = [];
    this.fieldErrors = {};

    const defaults: Record<string, unknown> = {};
    if (schema) {
      for (const f of schema.fields) {
        if (initialFields && Object.prototype.hasOwnProperty.call(initialFields, f.name)) {
          defaults[f.name] = initialFields[f.name];
        } else if (f.default !== undefined) {
          defaults[f.name] = f.default;
        } else if (f.type === 'boolean') {
          defaults[f.name] = false;
        } else {
          defaults[f.name] = '';
        }
      }
    }
    this.fieldValues = defaults;

    if (immediateCompile) {
      void this.compilePreset();
    } else {
      this.scheduleCompile();
    }
  }

  private handleFieldChange(fieldName: string, value: unknown): void {
    this.fieldValues = { ...this.fieldValues, [fieldName]: value };
    if (this.fieldErrors[fieldName]) {
      const nextErrs = { ...this.fieldErrors };
      delete nextErrs[fieldName];
      this.fieldErrors = nextErrs;
    }
    this.scheduleCompile();
  }

  private scheduleCompile(): void {
    if (this.compileTimer !== null) {
      clearTimeout(this.compileTimer);
      this.compileTimer = null;
    }
    if (this.compileDebounceMs <= 0) {
      void this.compilePreset();
      return;
    }
    this.compileTimer = setTimeout(() => {
      this.compileTimer = null;
      void this.compilePreset();
    }, this.compileDebounceMs);
  }

  private isFieldEffectivelyRequired(field: JiraPresetFieldSchema): boolean {
    // Per B4 contract: account_id is optional when project_id is passed to compile.
    if (field.name === 'account_id' && this.projectId) {
      return false;
    }
    return field.required;
  }

  private buildCompileFields(): Record<string, unknown> {
    const schema = this.selectedPreset;
    const out: Record<string, unknown> = {};
    if (!schema) return out;
    for (const f of schema.fields) {
      const raw = this.fieldValues[f.name];
      if (typeof raw === 'string') {
        const trimmed = raw.trim();
        if (trimmed !== '') {
          out[f.name] = trimmed;
        }
      } else if (raw !== undefined && raw !== null) {
        out[f.name] = raw;
      }
    }
    return out;
  }

  private async compilePreset(): Promise<void> {
    const schema = this.selectedPreset;
    if (!schema) return;

    const seq = ++this.compileSeq;
    const fields = this.buildCompileFields();

    // Client-side missing-required check so Save stays disabled before hitting the API.
    const missing: string[] = [];
    for (const f of schema.fields) {
      if (this.isFieldEffectivelyRequired(f)) {
        const val = fields[f.name];
        if (val === undefined || val === null || val === '') {
          missing.push(`${f.name} is required`);
        }
      }
    }
    if (missing.length > 0) {
      this.compiling = false;
      this.compileErrors = missing;
      this.emitFormChange({
        types: [],
        rules: [],
        form: { preset: schema.id, version: schema.version, fields },
        valid: false,
        errors: missing,
      });
      return;
    }

    this.compiling = true;
    this.compileErrors = [];
    this.fieldErrors = {};

    const body: Record<string, unknown> = {
      preset: schema.id,
      fields,
    };
    if (this.projectId) {
      body['project_id'] = this.projectId;
    }

    try {
      const res = await apiFetch('/api/v1/trigger-presets/compile', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
        suppressAccessDeniedToast: true,
      });
      if (seq !== this.compileSeq || !this.isConnected) return;

      if (!res.ok) {
        let parsed: unknown = null;
        try {
          parsed = await res.json();
        } catch {
          // non-JSON error body
        }
        const { fieldErrors, messages } = parseJiraPresetCompileErrors(parsed);
        const fallback =
          messages.length > 0 ? messages : [`Failed to compile preset (HTTP ${res.status})`];
        this.fieldErrors = fieldErrors;
        this.compileErrors = fallback;
        this.compiling = false;
        this.emitFormChange({
          types: [],
          rules: [],
          form: { preset: schema.id, version: schema.version, fields },
          valid: false,
          errors: fallback,
        });
        return;
      }

      const compiled = (await res.json()) as JiraCompiledTriggerPreset;
      if (seq !== this.compileSeq || !this.isConnected) return;

      this.compiling = false;
      this.compileErrors = [];
      this.fieldErrors = {};

      const suggestedActions =
        compiled.suggested_actions && compiled.suggested_actions.length > 0
          ? compiled.suggested_actions
          : compiled.suggested_action
            ? [compiled.suggested_action]
            : undefined;

      let subject: FormAuthoringSubject | undefined;
      if (compiled.subject?.mode) {
        subject = {
          mode: compiled.subject.mode,
          ...(compiled.subject.expr ? { expr: compiled.subject.expr } : {}),
          ...(compiled.subject.coalesce_window
            ? { coalesceWindow: compiled.subject.coalesce_window }
            : {}),
        };
      }

      const output: FormAuthoringOutput = {
        types: compiled.match?.types ?? [],
        rules: compiled.match?.rules ?? [],
        form: compiled.form,
        valid: true,
        ...(suggestedActions ? { suggestedActions } : {}),
        ...(subject ? { subject } : {}),
      };
      this.emitFormChange(output);
    } catch {
      if (seq !== this.compileSeq || !this.isConnected) return;
      this.compiling = false;
      const errMsg = ['Failed to compile Jira preset'];
      this.compileErrors = errMsg;
      this.emitFormChange({
        types: [],
        rules: [],
        form: { preset: schema.id, version: schema.version, fields },
        valid: false,
        errors: errMsg,
      });
    }
  }

  private renderField(field: JiraPresetFieldSchema) {
    const val = this.fieldValues[field.name];
    const fieldError = this.fieldErrors[field.name];
    const required = this.isFieldEffectivelyRequired(field);
    const helpText =
      field.name === 'account_id' && this.projectId
        ? `${field.help ? `${field.help} ` : ''}(Optional — defaults to this project's assigned Jira service account.)`
        : field.help;

    if (field.type === 'boolean') {
      return html`
        <div data-jira-preset-field=${field.name}>
          <sl-switch
            size="small"
            ?checked=${Boolean(val)}
            @sl-change=${(e: Event) => {
              this.handleFieldChange(field.name, (e.target as HTMLInputElement).checked);
            }}
          >
            ${field.name}
          </sl-switch>
          ${helpText ? html`<div class="preset-description">${helpText}</div>` : nothing}
          ${fieldError ? html`<div class="field-error">${fieldError}</div>` : nothing}
        </div>
      `;
    }

    if (Array.isArray(field.enum) && field.enum.length > 0) {
      return html`
        <div data-jira-preset-field=${field.name}>
          <sl-select
            label=${field.name}
            help-text=${helpText || ''}
            size="small"
            hoist
            ?required=${required}
            .value=${typeof val === 'string' ? val : ''}
            @sl-change=${(e: Event) => {
              this.handleFieldChange(field.name, (e.target as HTMLSelectElement).value);
            }}
          >
            ${field.enum.map((opt) => html`<sl-option value=${opt}>${opt}</sl-option>`)}
          </sl-select>
          ${fieldError ? html`<div class="field-error">${fieldError}</div>` : nothing}
        </div>
      `;
    }

    return html`
      <div data-jira-preset-field=${field.name}>
        <sl-input
          label=${field.name}
          help-text=${helpText || ''}
          size="small"
          ?required=${required}
          .value=${typeof val === 'string' ? val : ''}
          @sl-input=${(e: Event) => {
            this.handleFieldChange(field.name, (e.target as HTMLInputElement).value);
          }}
        ></sl-input>
        ${fieldError ? html`<div class="field-error">${fieldError}</div>` : nothing}
      </div>
    `;
  }

  override render() {
    if (this.loading) {
      return html`
        <div class="loading-row" data-testid="jira-preset-form-loading">
          <sl-spinner></sl-spinner>
          Loading Jira presets…
        </div>
      `;
    }

    if (this.loadError) {
      return html`
        <sl-alert variant="warning" open data-testid="jira-preset-form-load-error">
          <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
          ${this.loadError}
        </sl-alert>
      `;
    }

    if (this.presets.length === 0) {
      return html`
        <div class="empty-notice" data-testid="jira-preset-form-empty">
          No Jira presets are available on this Hub. Switch to Advanced (CEL) to author a Jira rule.
        </div>
      `;
    }

    const preset = this.selectedPreset;

    return html`
      <div class="form-stack" data-testid="jira-preset-form">
        <sl-select
          label="Jira preset"
          size="small"
          hoist
          data-jira-preset-select
          .value=${this.selectedPresetId}
          @sl-change=${(e: Event) => {
            const nextId = (e.target as HTMLSelectElement).value;
            if (nextId && nextId !== this.selectedPresetId) {
              this.selectPreset(nextId, true);
            }
          }}
        >
          ${this.presets.map((p) => html`<sl-option value=${p.id}>${p.title || p.id}</sl-option>`)}
        </sl-select>

        ${preset?.description
          ? html`<p class="preset-description">${preset.description}</p>`
          : nothing}
        ${preset ? preset.fields.map((f) => this.renderField(f)) : nothing}
        ${this.compiling
          ? html`
              <div class="loading-row" data-testid="jira-preset-compiling">
                <sl-spinner></sl-spinner>
                Compiling preset…
              </div>
            `
          : nothing}
        ${this.compileErrors.length > 0
          ? html`
              <sl-alert variant="danger" open data-testid="jira-preset-compile-error">
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${this.compileErrors.join('; ')}
              </sl-alert>
            `
          : nothing}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-jira-preset-form': ScionJiraPresetForm;
  }
}
