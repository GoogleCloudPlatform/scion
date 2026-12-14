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
 * Project GitHub page — Event Automations section (M5.3a).
 *
 * Renders grouped automation cards for the non-command GitHub presets
 * (`github.pr_opened`, `github.pr_updated`, `github.issue_opened`,
 * `github.label_added`, `github.review_submitted`), with Add / Edit / Pause /
 * Resume / Delete dialogs compiling via `/api/v1/trigger-presets/compile`.
 *
 * Gated on `enabled` (owned by `scion-github-automation-tab` via
 * `githubTriggersEnabled()`): renders nothing and makes zero requests when off.
 */

import { LitElement, html, css, nothing, type PropertyValues } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch, extractApiError } from '../../../client/api.js';
import { formatRelative } from '../../../utils/time.js';
import { resourceStyles } from '../../shared/resource-styles.js';
import { DialogKeyboardController } from '../../shared/dialog-keyboard.js';
import {
  extractTriggerWarningMessages,
  getTriggerActions,
  type ProjectAgentOption,
  type TriggerActionSpec,
  type TriggerDefinition,
} from '../types.js';
import '../action-editor.js';
import '../where-editor.js';
import './github-action-options.js';
import { GITHUB_SOURCE_KIND } from './constants.js';
import { createDefaultGitHubDispatchAction } from './github-action-options.js';
import {
  AUTHOR_ASSOCIATIONS,
  EVENT_PRESET_META,
  GITHUB_COMMENT_ACTION_TYPE,
  GITHUB_EVENT_PRESET_IDS,
  GITHUB_ISSUE_OPENED_PRESET_ID,
  GITHUB_LABEL_ADDED_PRESET_ID,
  GITHUB_PR_OPENED_PRESET_ID,
  GITHUB_PR_UPDATED_PRESET_ID,
  GITHUB_REVIEW_SUBMITTED_PRESET_ID,
  REVIEW_SUBMITTED_STATES,
  buildEventFiresOnSentence,
  buildGitHubPresetCreateRequest,
  buildGitHubPresetPatchRequest,
  computeWideningReasons,
  createDefaultEventFields,
  defaultEventTriggerName,
  hasBlankAckComment,
  parseGitHubEventForm,
  parseListInput,
  parsePresetCompileFieldErrors,
  triggerHasAckComment,
  type CompiledTriggerPreset,
  type GitHubEventFormFields,
  type GitHubEventPresetId,
  type GitHubIssueOpenedFormFields,
  type GitHubLabelAddedFormFields,
  type GitHubPROpenedFormFields,
  type GitHubPRUpdatedFormFields,
  type GitHubReviewSubmittedFormFields,
  type ReviewSubmittedState,
  type TriggerPresetSchema,
} from './types.js';

@customElement('scion-github-event-automations')
export class ScionGithubEventAutomations extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);
  @property({ type: Boolean })
  enabled = false;

  @property({ type: String })
  projectId = '';

  @property({ type: Array })
  triggers: TriggerDefinition[] = [];

  @property({ type: Array })
  agents: ProjectAgentOption[] = [];

  @property({ type: Array })
  presetSchemas: TriggerPresetSchema[] = [];

  /** Debounce delay (ms) before calling `/api/v1/trigger-presets/compile`. */
  @property({ type: Number })
  compileDebounceMs = 300;

  @state() private error: string | null = null;
  @state() private saveWarnings: string[] = [];

  // Add / Edit dialog state
  @state() private dialogOpen = false;
  @state() private editingTrigger: TriggerDefinition | null = null;
  @state() private selectedPreset: GitHubEventPresetId = GITHUB_PR_OPENED_PRESET_ID;
  @state() private formName = '';
  @state() private formFields: GitHubEventFormFields = createDefaultEventFields(
    GITHUB_PR_OPENED_PRESET_ID
  );
  @state() private formListText = 'default';
  @state() private formActions: TriggerActionSpec[] = [createDefaultGitHubDispatchAction()];
  @state() private formSubjectMode = 'new';

  @state() private compiling = false;
  @state() private compiled: CompiledTriggerPreset | null = null;
  @state() private compileError: string | null = null;
  @state() private compileFieldErrors: Record<string, string> = {};

  @state() private saving = false;
  @state() private saveError: string | null = null;
  @state() private comboboxReady = false;

  // Delete confirmation dialog state
  @state() private deleteTarget: TriggerDefinition | null = null;
  @state() private deleting = false;

  private nameManuallyEdited = false;
  private compileTimer: ReturnType<typeof setTimeout> | null = null;
  private compileSeq = 0;
  private compileInFlight: Promise<void> | null = null;
  private hasCompiledOnce = false;
  private comboboxLoadFailed = false;

  static override styles = [
    resourceStyles,
    css`
      :host {
        display: block;
      }

      .section-card {
        background: var(--scion-surface);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius-lg);
        padding: 1.25rem;
      }

      .card-header {
        display: flex;
        align-items: center;
        justify-content: space-between;
        flex-wrap: wrap;
        gap: 0.75rem;
        margin-bottom: 1rem;
      }

      .card-header h2 {
        margin: 0;
        font-size: 1.0625rem;
        font-weight: 600;
        color: var(--scion-text);
      }

      .card-header-sub {
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
      }

      .event-groups {
        display: flex;
        flex-direction: column;
        gap: 1rem;
      }

      .event-group {
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
      }

      .event-group-header {
        display: flex;
        align-items: center;
        justify-content: flex-start;
        flex-wrap: wrap;
        gap: 0.5rem;
      }

      .event-group-title {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        font-size: 0.875rem;
        font-weight: 600;
        color: var(--scion-text);
      }

      .event-cards-grid {
        display: grid;
        grid-template-columns: repeat(auto-fill, minmax(20rem, 1fr));
        gap: 0.75rem;
      }

      .automation-card {
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        padding: 0.875rem 1rem;
        display: flex;
        flex-direction: column;
        gap: 0.5rem;
      }

      .automation-card-top {
        display: flex;
        align-items: flex-start;
        justify-content: space-between;
        gap: 0.5rem;
      }

      .automation-name {
        font-family: var(--scion-font-mono);
        font-size: 0.8125rem;
        font-weight: 600;
        color: var(--scion-text);
        word-break: break-word;
      }

      .automation-status {
        display: flex;
        align-items: center;
        gap: 0.375rem;
        flex-shrink: 0;
      }

      .automation-sentence {
        font-size: 0.8125rem;
        color: var(--scion-text);
        line-height: 1.4;
      }

      .automation-action {
        font-size: 0.8125rem;
        color: var(--scion-text-muted);
      }

      .automation-meta {
        display: flex;
        flex-wrap: wrap;
        gap: 0.375rem;
        align-items: center;
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }

      .automation-card-footer {
        display: flex;
        align-items: center;
        justify-content: flex-end;
        gap: 0.375rem;
        margin-top: auto;
        padding-top: 0.5rem;
        border-top: 1px solid var(--scion-border);
      }

      .dialog-form {
        display: flex;
        flex-direction: column;
        gap: 1rem;
      }

      .field-grid {
        display: grid;
        grid-template-columns: 1fr 1fr;
        gap: 0.75rem;
      }

      .field-group {
        display: flex;
        flex-direction: column;
        gap: 0.375rem;
      }

      .field-label {
        font-size: 0.875rem;
        font-weight: 600;
        color: var(--scion-text);
      }

      .field-help {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }

      .field-error {
        font-size: 0.75rem;
        color: var(--sl-color-danger-700);
      }

      .assoc-grid {
        display: flex;
        flex-wrap: wrap;
        gap: 0.5rem 1rem;
      }

      .toggles-row {
        display: flex;
        flex-wrap: wrap;
        gap: 0.75rem 1.25rem;
      }

      .fires-on-banner {
        padding: 0.75rem 1rem;
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        font-size: 0.8125rem;
        color: var(--scion-text);
      }

      .widening-list {
        margin: 0.375rem 0 0 1.25rem;
        padding: 0;
      }

      .section-divider {
        border-top: 1px solid var(--scion-border);
        padding-top: 0.75rem;
      }
    `,
  ];

  override disconnectedCallback(): void {
    this.clearCompileTimer();
    super.disconnectedCallback();
  }

  override updated(changed: PropertyValues): void {
    if (changed.has('presetSchemas') && this.dialogOpen) {
      this.ensureComboboxLoaded();
    }
  }

  private clearCompileTimer(): void {
    if (this.compileTimer !== null) {
      clearTimeout(this.compileTimer);
      this.compileTimer = null;
    }
  }

  private emitTriggersChanged(): void {
    this.dispatchEvent(
      new CustomEvent('triggers-changed', {
        bubbles: true,
        composed: true,
      })
    );
  }

  private schemaForPreset(presetId: GitHubEventPresetId): TriggerPresetSchema | undefined {
    return this.presetSchemas.find((p) => p.id === presetId);
  }

  private fieldOptionSource(presetId: GitHubEventPresetId, fieldName: string): string {
    return (
      this.schemaForPreset(presetId)?.fields.find((f) => f.name === fieldName)?.options?.source ??
      ''
    );
  }

  private ensureComboboxLoaded(): void {
    if (this.comboboxReady || this.comboboxLoadFailed) return;
    const schema = this.schemaForPreset(this.selectedPreset);
    if (!schema || !schema.fields.some((f) => Boolean(f.options?.source))) return;
    void import('./github-options-combobox.js')
      .then(() => {
        this.comboboxReady = true;
      })
      .catch((err: unknown) => {
        if (!this.comboboxLoadFailed) {
          this.comboboxLoadFailed = true;
          console.warn('Failed to load GitHub options combobox; using free text input', err);
        }
      });
  }

  private initialListText(presetId: GitHubEventPresetId, fields: GitHubEventFormFields): string {
    if (presetId === GITHUB_PR_OPENED_PRESET_ID || presetId === GITHUB_PR_UPDATED_PRESET_ID) {
      return (fields as GitHubPROpenedFormFields).base_branches.join(', ');
    }
    if (presetId === GITHUB_ISSUE_OPENED_PRESET_ID) {
      return (fields as GitHubIssueOpenedFormFields).labels_any.join(', ');
    }
    return '';
  }

  openAddDialog(presetId: GitHubEventPresetId = GITHUB_PR_OPENED_PRESET_ID): void {
    this.clearCompileTimer();
    this.compileSeq++;
    this.editingTrigger = null;
    this.selectedPreset = presetId;
    const defaults = createDefaultEventFields(presetId);
    this.formFields = defaults;
    this.formListText = this.initialListText(presetId, defaults);
    this.formName = defaultEventTriggerName(presetId, defaults);
    this.nameManuallyEdited = false;
    this.formActions = [createDefaultGitHubDispatchAction()];
    this.formSubjectMode = EVENT_PRESET_META[presetId].defaultSubjectMode;
    this.compiled = null;
    this.compiling = false;
    this.hasCompiledOnce = false;
    this.compileError = null;
    this.compileFieldErrors = {};
    this.saveError = null;
    this.dialogOpen = true;
    this.ensureComboboxLoaded();
    if (this.canCompileCurrentFields()) {
      this.scheduleCompile();
    }
  }

  openEditDialog(tr: TriggerDefinition): void {
    const parsed = parseGitHubEventForm(tr.match.form);
    if (!parsed) return;
    this.clearCompileTimer();
    this.compileSeq++;
    this.editingTrigger = tr;
    this.selectedPreset = parsed.preset;
    this.formFields = { ...parsed.fields };
    this.formListText = this.initialListText(parsed.preset, parsed.fields);
    this.formName = tr.name;
    this.nameManuallyEdited = true;
    const existingActions = getTriggerActions(tr);
    this.formActions =
      existingActions.length > 0
        ? existingActions.map((a) => ({ ...a }))
        : [createDefaultGitHubDispatchAction()];
    this.formSubjectMode = tr.subject.mode || EVENT_PRESET_META[parsed.preset].defaultSubjectMode;

    const storedRules =
      tr.match.rules && tr.match.rules.length > 0
        ? tr.match.rules.map((r) => ({ dialect: r.dialect, expr: r.expr }))
        : tr.match.expr
          ? [{ dialect: tr.match.dialect || 'cel', expr: tr.match.expr }]
          : [];
    const storedSubject: CompiledTriggerPreset['subject'] = {
      mode: tr.subject.mode || EVENT_PRESET_META[parsed.preset].defaultSubjectMode,
    };
    if (tr.subject.expr) storedSubject.expr = tr.subject.expr;
    if (tr.subject.coalesce_window) storedSubject.coalesce_window = tr.subject.coalesce_window;
    const storedForm: CompiledTriggerPreset['form'] =
      tr.match.form && typeof tr.match.form === 'object'
        ? (JSON.parse(JSON.stringify(tr.match.form)) as CompiledTriggerPreset['form'])
        : {
            preset: parsed.preset,
            version: parsed.version,
            fields: { ...(parsed.fields as unknown as Record<string, unknown>) },
          };
    this.compiled = {
      match: {
        types: [...(tr.match.types ?? [])],
        rules: storedRules,
      },
      subject: storedSubject,
      form: storedForm,
    };
    this.compiling = false;
    this.hasCompiledOnce = true;
    this.compileError = null;
    this.compileFieldErrors = {};
    this.saveError = null;
    this.dialogOpen = true;
    this.ensureComboboxLoaded();
  }

  private closeDialog(): void {
    this.clearCompileTimer();
    this.dialogOpen = false;
    this.editingTrigger = null;
  }

  private selectPreset(presetId: GitHubEventPresetId): void {
    if (this.editingTrigger) return;
    this.clearCompileTimer();
    this.compileSeq++;
    this.selectedPreset = presetId;
    const defaults = createDefaultEventFields(presetId);
    this.formFields = defaults;
    this.formListText = this.initialListText(presetId, defaults);
    if (!this.nameManuallyEdited) {
      this.formName = defaultEventTriggerName(presetId, defaults);
    }
    this.formSubjectMode = EVENT_PRESET_META[presetId].defaultSubjectMode;
    this.compiled = null;
    this.compiling = false;
    this.hasCompiledOnce = false;
    this.compileError = null;
    this.compileFieldErrors = {};
    this.ensureComboboxLoaded();
    if (this.canCompileCurrentFields()) {
      this.scheduleCompile();
    }
  }

  private updateFields(patch: Record<string, unknown>): void {
    this.formFields = {
      ...(this.formFields as unknown as Record<string, unknown>),
      ...patch,
    } as unknown as GitHubEventFormFields;
    if (!this.nameManuallyEdited && !this.editingTrigger) {
      this.formName = defaultEventTriggerName(this.selectedPreset, this.formFields);
    }
    this.scheduleCompile();
  }

  private toggleAssociation(assoc: string, checked: boolean): void {
    const raw = (this.formFields as unknown as Record<string, unknown>)['allowed_associations'];
    const current = new Set<string>(Array.isArray(raw) ? (raw as string[]) : []);
    if (checked) {
      current.add(assoc);
    } else {
      current.delete(assoc);
    }
    const ordered = AUTHOR_ASSOCIATIONS.filter((a) => current.has(a));
    this.updateFields({ allowed_associations: ordered });
  }

  private toggleReviewState(st: ReviewSubmittedState, checked: boolean): void {
    const f = this.formFields as GitHubReviewSubmittedFormFields;
    const current = new Set<ReviewSubmittedState>(f.states);
    if (checked) {
      current.add(st);
    } else {
      current.delete(st);
    }
    const ordered = REVIEW_SUBMITTED_STATES.filter((s) => current.has(s));
    this.updateFields({ states: ordered });
  }

  private canCompileCurrentFields(): boolean {
    if (this.selectedPreset === GITHUB_LABEL_ADDED_PRESET_ID) {
      const f = this.formFields as GitHubLabelAddedFormFields;
      return f.label.trim().length > 0;
    }
    return true;
  }

  private scheduleCompile(): void {
    this.clearCompileTimer();
    this.compileSeq++;
    if (!this.canCompileCurrentFields()) {
      this.compiled = null;
      this.compiling = false;
      this.compileError = null;
      this.compileFieldErrors = {};
      return;
    }
    this.compiled = null;
    this.compiling = true;
    this.compileError = null;
    this.compileFieldErrors = {};
    const delay = Math.max(0, this.compileDebounceMs);
    if (delay === 0) {
      void this.runCompile();
      return;
    }
    this.compileTimer = setTimeout(() => {
      this.compileTimer = null;
      void this.runCompile();
    }, delay);
  }

  private buildCompileFieldsPayload(): Record<string, unknown> {
    switch (this.selectedPreset) {
      case GITHUB_PR_OPENED_PRESET_ID: {
        const f = this.formFields as GitHubPROpenedFormFields;
        return {
          base_branches: [...f.base_branches],
          include_drafts: f.include_drafts,
          include_forks: f.include_forks,
          allowed_associations: [...f.allowed_associations],
          allow_bots: f.allow_bots,
        };
      }
      case GITHUB_PR_UPDATED_PRESET_ID: {
        const f = this.formFields as GitHubPRUpdatedFormFields;
        return {
          base_branches: [...f.base_branches],
          include_drafts: f.include_drafts,
          include_forks: f.include_forks,
          allowed_associations: [...f.allowed_associations],
          allow_bots: f.allow_bots,
          coalesce_window: f.coalesce_window.trim() || '0s',
        };
      }
      case GITHUB_ISSUE_OPENED_PRESET_ID: {
        const f = this.formFields as GitHubIssueOpenedFormFields;
        return {
          labels_any: [...f.labels_any],
          allowed_associations: [...f.allowed_associations],
          allow_bots: f.allow_bots,
        };
      }
      case GITHUB_LABEL_ADDED_PRESET_ID: {
        const f = this.formFields as GitHubLabelAddedFormFields;
        return {
          label: f.label.trim(),
          on: f.on,
          include_forks: f.include_forks,
          allow_bots: f.allow_bots,
        };
      }
      case GITHUB_REVIEW_SUBMITTED_PRESET_ID: {
        const f = this.formFields as GitHubReviewSubmittedFormFields;
        return {
          states: [...f.states],
          allowed_associations: [...f.allowed_associations],
          include_forks: f.include_forks,
          allow_bots: f.allow_bots,
        };
      }
    }
  }

  async runCompile(): Promise<void> {
    if (!this.enabled) return;
    if (!this.canCompileCurrentFields()) {
      this.compiled = null;
      this.compiling = false;
      return;
    }
    const seq = ++this.compileSeq;
    this.compiling = true;
    this.compileError = null;
    this.compileFieldErrors = {};

    const payload = {
      preset: this.selectedPreset,
      fields: this.buildCompileFieldsPayload(),
    };

    const run = (async () => {
      try {
        const res = await apiFetch('/api/v1/trigger-presets/compile', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(payload),
          suppressAccessDeniedToast: true,
        });
        if (seq !== this.compileSeq) return;
        if (!res.ok) {
          const cloned = res.clone();
          let parsedFieldErrors: Record<string, string> = {};
          try {
            const parsedBody = (await cloned.json()) as unknown;
            parsedFieldErrors = parsePresetCompileFieldErrors(parsedBody);
          } catch {
            parsedFieldErrors = {};
          }
          const errMsg = await extractApiError(res, `HTTP ${res.status}`);
          if (seq !== this.compileSeq) return;
          this.compileFieldErrors = parsedFieldErrors;
          this.compiled = null;
          this.compileError = errMsg;
          return;
        }
        const data = (await res.json()) as CompiledTriggerPreset;
        if (seq !== this.compileSeq) return;
        this.compiled = data;
        this.hasCompiledOnce = true;
        this.compileError = null;
        this.compileFieldErrors = {};
      } catch (err) {
        if (seq !== this.compileSeq) return;
        this.compiled = null;
        this.compileError = err instanceof Error ? err.message : 'Failed to compile event preset';
      } finally {
        if (seq === this.compileSeq) {
          this.compiling = false;
          this.compileInFlight = null;
        }
      }
    })();
    this.compileInFlight = run;
    await run;
  }

  private async submitForm(): Promise<void> {
    if (!this.enabled || !this.projectId) return;
    let committedDraft = false;
    const comboboxes = this.shadowRoot?.querySelectorAll('scion-github-options-combobox');
    if (comboboxes) {
      for (const node of comboboxes) {
        const cb = node as HTMLElement & { commitPendingDraft?: () => boolean };
        if (typeof cb.commitPendingDraft === 'function' && cb.commitPendingDraft()) {
          committedDraft = true;
        }
      }
    }
    if (committedDraft || this.compileTimer !== null) {
      this.clearCompileTimer();
      await this.runCompile();
    } else if (this.compileInFlight) {
      await this.compileInFlight;
    }
    if (!this.compiled || Object.keys(this.compileFieldErrors).length > 0) return;
    const trimmedName = this.formName.trim();
    if (!trimmedName) {
      this.saveError = 'Trigger name is required.';
      return;
    }
    if (hasBlankAckComment(this.formActions)) {
      this.saveError = 'Acknowledgement comment body is required while enabled.';
      return;
    }

    this.saving = true;
    this.saveError = null;
    this.saveWarnings = [];
    try {
      const basePath = `/api/v1/projects/${encodeURIComponent(this.projectId)}/triggers`;
      let url = basePath;
      let method: 'POST' | 'PATCH' = 'POST';
      let body: Record<string, unknown>;

      if (this.editingTrigger) {
        url = `${basePath}/${encodeURIComponent(this.editingTrigger.id)}`;
        method = 'PATCH';
        body = buildGitHubPresetPatchRequest({
          original: this.editingTrigger,
          name: trimmedName,
          compiled: this.compiled,
          actions: this.formActions,
          subjectMode: this.formSubjectMode,
        });
        if (Object.keys(body).length === 0) {
          this.closeDialog();
          return;
        }
      } else {
        body = buildGitHubPresetCreateRequest({
          name: trimmedName,
          compiled: this.compiled,
          actions: this.formActions,
          subjectMode: this.formSubjectMode,
        });
      }

      const res = await apiFetch(url, {
        method,
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
        suppressAccessDeniedToast: true,
      });
      if (!res.ok) {
        this.saveError =
          res.status === 403
            ? 'You do not have permission to modify triggers in this project.'
            : await extractApiError(res, `HTTP ${res.status}`);
        return;
      }
      let savedBody: unknown = null;
      try {
        savedBody = (await res.json()) as unknown;
      } catch {
        // Empty or non-JSON success body
      }
      this.saveWarnings = extractTriggerWarningMessages(savedBody);
      this.closeDialog();
      this.emitTriggersChanged();
    } catch (err) {
      this.saveError = err instanceof Error ? err.message : 'Failed to save automation';
    } finally {
      this.saving = false;
    }
  }

  private async togglePauseResume(tr: TriggerDefinition): Promise<void> {
    if (!this.enabled || !this.projectId) return;
    const verb = tr.status === 'active' ? 'pause' : 'resume';
    this.error = null;
    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/triggers/${encodeURIComponent(tr.id)}/${verb}`,
        { method: 'POST', suppressAccessDeniedToast: true }
      );
      if (!res.ok) {
        this.error = await extractApiError(res, `HTTP ${res.status}`);
        return;
      }
      this.emitTriggersChanged();
    } catch (err) {
      this.error = err instanceof Error ? err.message : `Failed to ${verb} automation`;
    }
  }

  private async confirmDelete(): Promise<void> {
    if (!this.enabled || !this.projectId || !this.deleteTarget) return;
    this.deleting = true;
    this.error = null;
    try {
      const target = this.deleteTarget;
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/triggers/${encodeURIComponent(target.id)}`,
        { method: 'DELETE', suppressAccessDeniedToast: true }
      );
      if (!res.ok) {
        this.error = await extractApiError(res, `HTTP ${res.status}`);
        return;
      }
      this.deleteTarget = null;
      this.emitTriggersChanged();
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Failed to delete automation';
    } finally {
      this.deleting = false;
    }
  }

  private renderActionSummary(tr: TriggerDefinition) {
    const actions = getTriggerActions(tr);
    if (actions.length === 0) return html`—`;
    const first = actions[0];
    const extra = actions.length > 1 ? html` <span>(+${actions.length - 1} more)</span>` : nothing;
    if (first.type === 'dispatch_agent') {
      return html`Start agent from <strong>${first.template || 'default'}</strong>${extra}`;
    }
    if (first.type === 'message') {
      return html`Message <strong>${first.agentName || first.agentId || 'agent'}</strong>${extra}`;
    }
    if (first.type === GITHUB_COMMENT_ACTION_TYPE) {
      return html`Comment on GitHub${extra}`;
    }
    return html`${first.type}${extra}`;
  }

  private renderAutomationMeta(tr: TriggerDefinition) {
    const parts: string[] = [];
    if (getTriggerActions(tr).some((a) => a.type === 'dispatch_agent')) {
      parts.push(tr.subject?.mode === 'reuse' ? 'reuse agent' : 'new agent');
    }
    if (tr.subject?.coalesce_window) {
      parts.push(`coalesce ${tr.subject.coalesce_window}`);
    }
    if (triggerHasAckComment(tr)) {
      parts.push('ack comment');
    }
    if (tr.lastFireAt) {
      parts.push(`fired ${formatRelative(tr.lastFireAt)}`);
    }
    if (parts.length === 0) return nothing;
    return html`
      <div class="automation-meta">
        ${parts.map((part, idx) =>
          idx === 0 ? html`<span>${part}</span>` : html`<span>· ${part}</span>`
        )}
      </div>
    `;
  }

  private renderAssociationsField(allowed: readonly string[]) {
    return html`
      <div class="field-group">
        <span class="field-label">Who may trigger</span>
        <div class="assoc-grid" data-testid="event-associations">
          ${AUTHOR_ASSOCIATIONS.map(
            (assoc) => html`
              <sl-checkbox
                size="small"
                ?checked=${allowed.includes(assoc)}
                data-assoc=${assoc}
                @sl-change=${(e: Event) => {
                  this.toggleAssociation(assoc, (e.target as HTMLInputElement).checked);
                }}
              >
                ${assoc}
              </sl-checkbox>
            `
          )}
        </div>
        ${this.compileFieldErrors['allowed_associations']
          ? html`<div class="field-error">${this.compileFieldErrors['allowed_associations']}</div>`
          : nothing}
      </div>
    `;
  }

  private renderPresetFields() {
    switch (this.selectedPreset) {
      case GITHUB_PR_OPENED_PRESET_ID: {
        const f = this.formFields as GitHubPROpenedFormFields;
        const branchesOptionSource = this.fieldOptionSource(
          GITHUB_PR_OPENED_PRESET_ID,
          'base_branches'
        );
        return html`
          <div class="field-group">
            ${this.dialogOpen && this.comboboxReady && branchesOptionSource
              ? html`
                  <scion-github-options-combobox
                    label="Base branches"
                    placeholder="default, release"
                    helpText="Target branches ('default' matches the repository's default branch; leave blank for any branch). Press Enter to add a custom branch."
                    .projectId=${this.projectId}
                    .optionSource=${branchesOptionSource}
                    ?multiple=${true}
                    .values=${f.base_branches}
                    data-testid="event-base-branches"
                    @values-changed=${(e: CustomEvent<{ values: string[] }>) => {
                      const next = e.detail.values;
                      this.formListText = next.join(', ');
                      this.updateFields({ base_branches: next });
                    }}
                  ></scion-github-options-combobox>
                `
              : html`
                  <sl-input
                    label="Base branches"
                    size="small"
                    placeholder="default, release"
                    help-text="Comma-separated target branches ('default' matches the repository's default branch; leave blank for any branch)."
                    .value=${this.formListText}
                    data-testid="event-base-branches"
                    @sl-input=${(e: Event) => {
                      const raw = (e.target as HTMLInputElement).value;
                      this.formListText = raw;
                      this.updateFields({ base_branches: parseListInput(raw) });
                    }}
                  ></sl-input>
                `}
            ${this.compileFieldErrors['base_branches']
              ? html`<div class="field-error">${this.compileFieldErrors['base_branches']}</div>`
              : nothing}
          </div>
          ${this.renderAssociationsField(f.allowed_associations)}
          <div class="toggles-row">
            <sl-checkbox
              size="small"
              ?checked=${f.include_drafts}
              data-testid="event-include-drafts"
              @sl-change=${(e: Event) => {
                this.updateFields({ include_drafts: (e.target as HTMLInputElement).checked });
              }}
            >
              Include drafts
            </sl-checkbox>
            <sl-checkbox
              size="small"
              ?checked=${f.include_forks}
              data-testid="event-include-forks"
              @sl-change=${(e: Event) => {
                this.updateFields({ include_forks: (e.target as HTMLInputElement).checked });
              }}
            >
              Include forks
            </sl-checkbox>
            <sl-checkbox
              size="small"
              ?checked=${f.allow_bots}
              data-testid="event-allow-bots"
              @sl-change=${(e: Event) => {
                this.updateFields({ allow_bots: (e.target as HTMLInputElement).checked });
              }}
            >
              Allow bots
            </sl-checkbox>
          </div>
        `;
      }

      case GITHUB_PR_UPDATED_PRESET_ID: {
        const f = this.formFields as GitHubPRUpdatedFormFields;
        const branchesOptionSource = this.fieldOptionSource(
          GITHUB_PR_UPDATED_PRESET_ID,
          'base_branches'
        );
        return html`
          <div class="field-grid">
            <div class="field-group">
              ${this.dialogOpen && this.comboboxReady && branchesOptionSource
                ? html`
                    <scion-github-options-combobox
                      label="Base branches"
                      placeholder="default"
                      helpText="Target branches ('default' matches the repo default branch; blank matches any). Press Enter to add a custom branch."
                      .projectId=${this.projectId}
                      .optionSource=${branchesOptionSource}
                      ?multiple=${true}
                      .values=${f.base_branches}
                      data-testid="event-base-branches"
                      @values-changed=${(e: CustomEvent<{ values: string[] }>) => {
                        const next = e.detail.values;
                        this.formListText = next.join(', ');
                        this.updateFields({ base_branches: next });
                      }}
                    ></scion-github-options-combobox>
                  `
                : html`
                    <sl-input
                      label="Base branches"
                      size="small"
                      placeholder="default"
                      help-text="Comma-separated target branches ('default' matches the repo default branch; blank matches any)."
                      .value=${this.formListText}
                      data-testid="event-base-branches"
                      @sl-input=${(e: Event) => {
                        const raw = (e.target as HTMLInputElement).value;
                        this.formListText = raw;
                        this.updateFields({ base_branches: parseListInput(raw) });
                      }}
                    ></sl-input>
                  `}
              ${this.compileFieldErrors['base_branches']
                ? html`<div class="field-error">${this.compileFieldErrors['base_branches']}</div>`
                : nothing}
            </div>
            <div class="field-group">
              <sl-input
                label="Coalesce window"
                size="small"
                placeholder="30s"
                help-text="Whole-second window across rapid pushes (0s disables, max 10m)."
                .value=${f.coalesce_window}
                data-testid="event-coalesce-window"
                @sl-input=${(e: Event) => {
                  this.updateFields({ coalesce_window: (e.target as HTMLInputElement).value });
                }}
              ></sl-input>
              ${this.compileFieldErrors['coalesce_window']
                ? html`<div class="field-error">${this.compileFieldErrors['coalesce_window']}</div>`
                : nothing}
            </div>
          </div>
          ${this.renderAssociationsField(f.allowed_associations)}
          <div class="toggles-row">
            <sl-checkbox
              size="small"
              ?checked=${f.include_drafts}
              data-testid="event-include-drafts"
              @sl-change=${(e: Event) => {
                this.updateFields({ include_drafts: (e.target as HTMLInputElement).checked });
              }}
            >
              Include drafts
            </sl-checkbox>
            <sl-checkbox
              size="small"
              ?checked=${f.include_forks}
              data-testid="event-include-forks"
              @sl-change=${(e: Event) => {
                this.updateFields({ include_forks: (e.target as HTMLInputElement).checked });
              }}
            >
              Include forks
            </sl-checkbox>
            <sl-checkbox
              size="small"
              ?checked=${f.allow_bots}
              data-testid="event-allow-bots"
              @sl-change=${(e: Event) => {
                this.updateFields({ allow_bots: (e.target as HTMLInputElement).checked });
              }}
            >
              Allow bots
            </sl-checkbox>
          </div>
        `;
      }

      case GITHUB_ISSUE_OPENED_PRESET_ID: {
        const f = this.formFields as GitHubIssueOpenedFormFields;
        const labelsOptionSource = this.fieldOptionSource(
          GITHUB_ISSUE_OPENED_PRESET_ID,
          'labels_any'
        );
        return html`
          <div class="field-group">
            ${this.dialogOpen && this.comboboxReady && labelsOptionSource
              ? html`
                  <scion-github-options-combobox
                    label="Match any of these labels (optional)"
                    placeholder="bug, triage"
                    helpText="Label names; leave blank to match all opened issues. Press Enter to add a custom label."
                    .projectId=${this.projectId}
                    .optionSource=${labelsOptionSource}
                    ?multiple=${true}
                    .values=${f.labels_any}
                    data-testid="event-labels-any"
                    @values-changed=${(e: CustomEvent<{ values: string[] }>) => {
                      const next = e.detail.values;
                      this.formListText = next.join(', ');
                      this.updateFields({ labels_any: next });
                    }}
                  ></scion-github-options-combobox>
                `
              : html`
                  <sl-input
                    label="Match any of these labels (optional)"
                    size="small"
                    placeholder="bug, triage"
                    help-text="Comma-separated label names; leave blank to match all opened issues."
                    .value=${this.formListText}
                    data-testid="event-labels-any"
                    @sl-input=${(e: Event) => {
                      const raw = (e.target as HTMLInputElement).value;
                      this.formListText = raw;
                      this.updateFields({ labels_any: parseListInput(raw) });
                    }}
                  ></sl-input>
                `}
            ${this.compileFieldErrors['labels_any']
              ? html`<div class="field-error">${this.compileFieldErrors['labels_any']}</div>`
              : nothing}
          </div>
          ${this.renderAssociationsField(f.allowed_associations)}
          <div class="toggles-row">
            <sl-checkbox
              size="small"
              ?checked=${f.allow_bots}
              data-testid="event-allow-bots"
              @sl-change=${(e: Event) => {
                this.updateFields({ allow_bots: (e.target as HTMLInputElement).checked });
              }}
            >
              Allow bots
            </sl-checkbox>
          </div>
        `;
      }

      case GITHUB_LABEL_ADDED_PRESET_ID: {
        const f = this.formFields as GitHubLabelAddedFormFields;
        const labelOptionSource = this.fieldOptionSource(GITHUB_LABEL_ADDED_PRESET_ID, 'label');
        return html`
          <div class="field-group">
            ${this.dialogOpen && this.comboboxReady && labelOptionSource
              ? html`
                  <scion-github-options-combobox
                    label="Label name"
                    placeholder="agent:review"
                    helpText="Exact GitHub label name that triggers this automation when added."
                    ?required=${true}
                    .projectId=${this.projectId}
                    .optionSource=${labelOptionSource}
                    .value=${f.label}
                    data-testid="event-label-input"
                    @sl-input=${(e: Event) => {
                      this.updateFields({ label: (e.target as HTMLInputElement).value });
                    }}
                  ></scion-github-options-combobox>
                `
              : html`
                  <sl-input
                    label="Label name"
                    size="small"
                    required
                    placeholder="agent:review"
                    help-text="Exact GitHub label name that triggers this automation when added."
                    .value=${f.label}
                    data-testid="event-label-input"
                    @sl-input=${(e: Event) => {
                      this.updateFields({ label: (e.target as HTMLInputElement).value });
                    }}
                  ></sl-input>
                `}
            ${this.compileFieldErrors['label']
              ? html`<div class="field-error" data-testid="event-label-error">
                  ${this.compileFieldErrors['label']}
                </div>`
              : nothing}
          </div>
          <div class="field-group">
            <sl-radio-group
              label="Applies to"
              size="small"
              .value=${f.on}
              data-testid="event-on-group"
              @sl-change=${(e: Event) => {
                this.updateFields({ on: (e.target as HTMLInputElement).value });
              }}
            >
              <sl-radio-button value="any">PRs & issues</sl-radio-button>
              <sl-radio-button value="pull_request">Pull requests</sl-radio-button>
              <sl-radio-button value="issue">Issues</sl-radio-button>
            </sl-radio-group>
          </div>
          <div class="toggles-row">
            ${f.on !== 'issue'
              ? html`
                  <sl-checkbox
                    size="small"
                    ?checked=${f.include_forks}
                    data-testid="event-include-forks"
                    @sl-change=${(e: Event) => {
                      this.updateFields({ include_forks: (e.target as HTMLInputElement).checked });
                    }}
                  >
                    Include forks
                  </sl-checkbox>
                `
              : nothing}
            <sl-checkbox
              size="small"
              ?checked=${f.allow_bots}
              data-testid="event-allow-bots"
              @sl-change=${(e: Event) => {
                this.updateFields({ allow_bots: (e.target as HTMLInputElement).checked });
              }}
            >
              Allow bots
            </sl-checkbox>
          </div>
        `;
      }

      case GITHUB_REVIEW_SUBMITTED_PRESET_ID: {
        const f = this.formFields as GitHubReviewSubmittedFormFields;
        return html`
          <div class="field-group">
            <span class="field-label">Review states</span>
            <div class="toggles-row" data-testid="event-review-states">
              ${REVIEW_SUBMITTED_STATES.map(
                (st) => html`
                  <sl-checkbox
                    size="small"
                    ?checked=${f.states.includes(st)}
                    data-review-state=${st}
                    @sl-change=${(e: Event) => {
                      this.toggleReviewState(st, (e.target as HTMLInputElement).checked);
                    }}
                  >
                    ${st}
                  </sl-checkbox>
                `
              )}
            </div>
            ${this.compileFieldErrors['states']
              ? html`<div class="field-error">${this.compileFieldErrors['states']}</div>`
              : nothing}
          </div>
          ${this.renderAssociationsField(f.allowed_associations)}
          <div class="toggles-row">
            <sl-checkbox
              size="small"
              ?checked=${f.include_forks}
              data-testid="event-include-forks"
              @sl-change=${(e: Event) => {
                this.updateFields({ include_forks: (e.target as HTMLInputElement).checked });
              }}
            >
              Include forks
            </sl-checkbox>
            <sl-checkbox
              size="small"
              ?checked=${f.allow_bots}
              data-testid="event-allow-bots"
              @sl-change=${(e: Event) => {
                this.updateFields({ allow_bots: (e.target as HTMLInputElement).checked });
              }}
            >
              Allow bots
            </sl-checkbox>
          </div>
        `;
      }
    }
  }

  private renderDialog() {
    const isEdit = Boolean(this.editingTrigger);
    const meta = EVENT_PRESET_META[this.selectedPreset];
    const editingForm = this.editingTrigger
      ? parseGitHubEventForm(this.editingTrigger.match.form)
      : null;
    const schema = this.schemaForPreset(this.selectedPreset);
    const activeVersion = this.compiled?.form.version ?? editingForm?.version;
    const versionDrift = Boolean(
      isEdit && activeVersion !== undefined && schema && activeVersion !== schema.version
    );

    const wideningFields = this.formFields as unknown as {
      allowed_associations?: readonly string[];
      include_forks?: boolean;
      allow_bots?: boolean;
    };
    const wideningReasons = computeWideningReasons(wideningFields, this.formActions);

    const canSave =
      !this.saving &&
      (Boolean(this.compiled) || (this.hasCompiledOnce && this.compiling)) &&
      Boolean(this.formName.trim()) &&
      !hasBlankAckComment(this.formActions) &&
      Object.keys(this.compileFieldErrors).length === 0;

    return html`
      <sl-dialog
        label=${isEdit ? `Edit automation — ${meta.label}` : 'Add event automation'}
        ?open=${this.dialogOpen}
        data-testid="event-automation-dialog"
        style="--width: 44rem;"
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.closeDialog();
        }}
      >
        <div class="dialog-form">
          ${versionDrift
            ? html`
                <sl-alert variant="warning" open data-testid="event-preset-version-drift-alert">
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  This automation was compiled with preset v${editingForm?.version} (current:
                  v${schema?.version}).
                  <sl-button
                    size="small"
                    variant="default"
                    data-testid="recompile-event-preset-btn"
                    style="margin-left: 0.5rem;"
                    @click=${() => void this.runCompile()}
                  >
                    Recompile
                  </sl-button>
                </sl-alert>
              `
            : nothing}

          <div class="field-grid">
            <sl-select
              label="Event"
              size="small"
              hoist
              ?disabled=${isEdit}
              .value=${this.selectedPreset}
              data-testid="event-preset-select"
              @sl-change=${(e: Event) => {
                const val = (e.target as HTMLSelectElement).value as GitHubEventPresetId;
                this.selectPreset(val);
              }}
            >
              ${GITHUB_EVENT_PRESET_IDS.map(
                (id) => html`<sl-option value=${id}>${EVENT_PRESET_META[id].label}</sl-option>`
              )}
            </sl-select>

            <sl-input
              label="Trigger name"
              size="small"
              required
              placeholder=${meta.defaultNamePrefix}
              help-text="Unique name for this trigger in the project."
              .value=${this.formName}
              data-testid="event-name-input"
              @sl-input=${(e: Event) => {
                this.nameManuallyEdited = true;
                this.formName = (e.target as HTMLInputElement).value;
              }}
            ></sl-input>
          </div>

          ${this.renderPresetFields()}

          <div class="section-divider">
            <scion-trigger-action-editor
              .actions=${this.formActions}
              .agents=${this.agents}
              .subjectMode=${this.formSubjectMode}
              .sourceKind=${GITHUB_SOURCE_KIND}
              .multiActionEnabled=${true}
              data-testid="event-action-editor"
              @actions-changed=${(e: CustomEvent<{ actions: TriggerActionSpec[] }>) => {
                this.formActions = e.detail.actions;
              }}
            ></scion-trigger-action-editor>
            <scion-github-action-options
              .actions=${this.formActions}
              .agents=${this.agents}
              .subjectMode=${this.formSubjectMode}
              .suggestedAckBody=${this.compiled?.suggested_action?.ackComment?.body ?? ''}
              data-testid="event-github-action-options"
              @actions-changed=${(e: CustomEvent<{ actions: TriggerActionSpec[] }>) => {
                this.formActions = e.detail.actions;
              }}
            ></scion-github-action-options>
          </div>

          ${this.formActions.some((a) => a.type === 'dispatch_agent')
            ? html`
                <div class="field-group section-divider">
                  <sl-radio-group
                    label="Agent per PR/issue"
                    size="small"
                    .value=${this.formSubjectMode}
                    data-testid="event-subject-mode"
                    @sl-change=${(e: Event) => {
                      this.formSubjectMode = (e.target as HTMLInputElement).value;
                    }}
                  >
                    <sl-radio-button value="new">New each time</sl-radio-button>
                    <sl-radio-button value="reuse">Reuse one</sl-radio-button>
                  </sl-radio-group>
                  <span class="field-help">
                    "Reuse one" delivers follow-up events on the same PR/issue to the existing
                    agent.
                  </span>
                </div>
              `
            : nothing}
          ${wideningReasons.length > 0
            ? html`
                <sl-alert variant="warning" open data-testid="event-widening-warning">
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  <strong>Widened eligibility</strong>
                  <ul class="widening-list">
                    ${wideningReasons.map((r) => html`<li>${r}</li>`)}
                  </ul>
                </sl-alert>
              `
            : nothing}

          <div class="fires-on-banner" data-testid="event-fires-on-summary">
            <strong>Fires on:</strong>
            ${buildEventFiresOnSentence(this.selectedPreset, this.formFields)}
          </div>

          ${this.compiled
            ? html`
                <sl-details
                  summary="Show compiled rule (CEL)"
                  data-testid="event-compiled-rule-details"
                >
                  <scion-trigger-where-editor
                    .rules=${this.compiled.match.rules}
                    .readonly=${true}
                  ></scion-trigger-where-editor>
                </sl-details>
              `
            : nothing}
          ${this.compileError
            ? html`
                <sl-alert variant="danger" open data-testid="event-compile-error">
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.compileError}
                </sl-alert>
              `
            : nothing}
          ${this.saveError
            ? html`
                <sl-alert variant="danger" open data-testid="event-save-error">
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.saveError}
                </sl-alert>
              `
            : nothing}
        </div>

        <sl-button slot="footer" variant="default" @click=${() => this.closeDialog()}>
          Cancel
        </sl-button>
        <sl-button
          slot="footer"
          variant="primary"
          ?loading=${this.saving || this.compiling}
          ?disabled=${!canSave}
          data-testid="save-event-automation-btn"
          @click=${() => void this.submitForm()}
        >
          ${isEdit ? 'Save changes' : 'Save'}
        </sl-button>
      </sl-dialog>
    `;
  }

  private renderDeleteDialog() {
    const target = this.deleteTarget;
    return html`
      <sl-dialog
        label="Delete event automation"
        ?open=${Boolean(target)}
        data-testid="delete-event-automation-dialog"
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.deleteTarget = null;
        }}
      >
        <p>Delete automation <strong>${target?.name || ''}</strong>? This cannot be undone.</p>
        <sl-button
          slot="footer"
          variant="default"
          @click=${() => {
            this.deleteTarget = null;
          }}
        >
          Cancel
        </sl-button>
        <sl-button
          slot="footer"
          variant="danger"
          ?loading=${this.deleting}
          data-testid="confirm-delete-event-automation-btn"
          @click=${() => void this.confirmDelete()}
        >
          Delete
        </sl-button>
      </sl-dialog>
    `;
  }

  override render() {
    if (!this.enabled) {
      return nothing;
    }

    const grouped = new Map<GitHubEventPresetId, TriggerDefinition[]>();
    for (const id of GITHUB_EVENT_PRESET_IDS) {
      grouped.set(id, []);
    }
    for (const tr of this.triggers) {
      const parsed = parseGitHubEventForm(tr.match?.form);
      if (parsed) {
        grouped.get(parsed.preset)?.push(tr);
      }
    }

    const nonEmptyGroups = GITHUB_EVENT_PRESET_IDS.filter(
      (id) => (grouped.get(id)?.length ?? 0) > 0
    );

    return html`
      <div class="section-card" data-testid="github-event-automations-section">
        <div class="card-header">
          <div>
            <h2>Event automations</h2>
            <div class="card-header-sub">
              React automatically when pull requests, issues, labels, or reviews change.
            </div>
          </div>
          <sl-button
            size="small"
            variant="primary"
            data-testid="add-event-automation-btn"
            @click=${() => this.openAddDialog()}
          >
            <sl-icon slot="prefix" name="plus-lg"></sl-icon>
            Add automation
          </sl-button>
        </div>

        ${this.error
          ? html`
              <sl-alert variant="danger" open style="margin-bottom: 1rem;">
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${this.error}
              </sl-alert>
            `
          : nothing}
        ${this.saveWarnings.length > 0
          ? html`
              <sl-alert
                variant="warning"
                open
                closable
                data-testid="github-automation-save-warnings"
                style="margin-bottom: 1rem;"
                @sl-after-hide=${(e: Event) => {
                  if (e.target !== e.currentTarget) return;
                  this.saveWarnings = [];
                }}
              >
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${this.saveWarnings.length === 1
                  ? this.saveWarnings[0]
                  : html`
                      <ul style="margin: 0; padding-left: 1.25rem;">
                        ${this.saveWarnings.map((w) => html`<li>${w}</li>`)}
                      </ul>
                    `}
              </sl-alert>
            `
          : nothing}
        ${nonEmptyGroups.length === 0
          ? html`
              <div class="empty-state" data-testid="event-automations-empty-state">
                <sl-icon name="lightning-charge"></sl-icon>
                <h3>No event automations configured</h3>
                <p>
                  Automatically start or message an agent, or post a comment, when a pull request is
                  opened or updated, an issue is opened, a label is added, or a review is submitted.
                </p>
                <sl-button size="small" variant="primary" @click=${() => this.openAddDialog()}>
                  <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                  Add automation
                </sl-button>
              </div>
            `
          : html`
              <div class="event-groups">
                ${nonEmptyGroups.map((presetId) => {
                  const meta = EVENT_PRESET_META[presetId];
                  const items = grouped.get(presetId) ?? [];
                  const schema = this.schemaForPreset(presetId);
                  return html`
                    <div
                      class="event-group"
                      data-testid="event-automation-group"
                      data-preset=${presetId}
                    >
                      <div class="event-group-header">
                        <div class="event-group-title">
                          <sl-icon name=${meta.icon}></sl-icon>
                          <span>${meta.label}</span>
                          <sl-badge variant="neutral" pill>${items.length}</sl-badge>
                        </div>
                        <sl-button
                          size="small"
                          variant="text"
                          data-testid="add-preset-btn"
                          data-preset=${presetId}
                          @click=${() => this.openAddDialog(presetId)}
                        >
                          <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                          Add
                        </sl-button>
                      </div>

                      <div class="event-cards-grid">
                        ${items.map((tr) => {
                          const parsed = parseGitHubEventForm(tr.match.form);
                          if (!parsed) return nothing;
                          const drifted = Boolean(schema && parsed.version !== schema.version);
                          return html`
                            <div
                              class="automation-card"
                              data-testid="event-automation-card"
                              data-preset=${presetId}
                              data-trigger-id=${tr.id}
                            >
                              <div class="automation-card-top">
                                <div class="automation-name">${tr.name}</div>
                                <div class="automation-status">
                                  <sl-badge
                                    variant=${tr.status === 'active' ? 'success' : 'neutral'}
                                  >
                                    ${tr.status}
                                  </sl-badge>
                                </div>
                              </div>

                              ${drifted
                                ? html`<sl-badge
                                    variant="warning"
                                    data-testid="event-preset-version-drift"
                                    >Preset updated — review</sl-badge
                                  >`
                                : nothing}

                              <div class="automation-sentence">
                                ${buildEventFiresOnSentence(parsed.preset, parsed.fields)}
                              </div>

                              <div class="automation-action">${this.renderActionSummary(tr)}</div>

                              ${this.renderAutomationMeta(tr)}

                              <div class="automation-card-footer">
                                <sl-button
                                  size="small"
                                  variant="default"
                                  data-testid="edit-event-automation-btn"
                                  @click=${() => this.openEditDialog(tr)}
                                >
                                  Edit
                                </sl-button>
                                <sl-button
                                  size="small"
                                  variant="default"
                                  data-testid="toggle-event-automation-btn"
                                  @click=${() => void this.togglePauseResume(tr)}
                                >
                                  ${tr.status === 'active' ? 'Pause' : 'Resume'}
                                </sl-button>
                                <sl-icon-button
                                  name="trash"
                                  label="Delete automation"
                                  data-testid="delete-event-automation-btn"
                                  @click=${() => {
                                    this.deleteTarget = tr;
                                  }}
                                ></sl-icon-button>
                              </div>
                            </div>
                          `;
                        })}
                      </div>
                    </div>
                  `;
                })}
              </div>
            `}
      </div>

      ${this.renderDialog()} ${this.renderDeleteDialog()}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-github-event-automations': ScionGithubEventAutomations;
  }
}
