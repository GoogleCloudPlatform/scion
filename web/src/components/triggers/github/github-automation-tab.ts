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
 * Project GitHub page — Automation tab (M5.1 vertical slice).
 *
 * Renders the Commands table for `github.command` triggers and an Add/Edit
 * dialog that compiles via `POST /api/v1/trigger-presets/compile` and saves
 * through `/api/v1/projects/{id}/triggers`.
 *
 * Gated on `githubTriggersEnabled()`: renders nothing and makes zero network
 * requests while `hub.github_triggers` (or `hub.triggers`) is off.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import type { ProjectGitHubInfo } from '../../../shared/types.js';
import { apiFetch, extractApiError } from '../../../client/api.js';
import { replaceUrl, stripBasePath } from '../../../client/navigation.js';
import { paginateAll } from '../../../client/paginate-all.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  githubTriggersEnabled,
} from '../../../utils/feature-flags.js';
import { DisplayZoneController } from '../../../utils/display-zone-controller.js';
import { formatRelative } from '../../../utils/time.js';
import { resourceStyles } from '../../shared/resource-styles.js';
import { DialogKeyboardController } from '../../shared/dialog-keyboard.js';
import {
  getTriggerActions,
  type ListTriggersResponse,
  type ProjectAgentOption,
  type TriggerActionSpec,
  type TriggerDefinition,
} from '../types.js';
import '../action-editor.js';
import '../where-editor.js';
import './github-unmatched-settings.js';
import './github-advanced-rules.js';
import './github-action-options.js';
import './github-event-automations.js';
import type { ScionGithubEventAutomations } from './github-event-automations.js';
import { createDefaultGitHubDispatchAction } from './github-action-options.js';
import {
  isAdvancedGitHubRule,
  type ProjectGitHubTriggerSettings,
} from './source-settings-types.js';
import { GITHUB_SOURCE_KIND } from './constants.js';
import {
  AUTHOR_ASSOCIATIONS,
  DEFAULT_ALLOWED_ASSOCIATIONS,
  GITHUB_COMMAND_PRESET_ID,
  buildCommandFiresOnSentence,
  buildGitHubCommandCreateRequest,
  buildGitHubCommandPatchRequest,
  computeWideningReasons,
  createDefaultCommandFields,
  hasBlankAckComment,
  isGitHubCommandTrigger,
  isGitHubEventAutomationTrigger,
  isGitHubEventPresetId,
  normalizeCommandWord,
  parseGitHubCommandForm,
  parsePresetCompileFieldErrors,
  triggerHasAckComment,
  type CommandOnTarget,
  type CompiledTriggerPreset,
  type GitHubCommandFormFields,
  type TriggerPresetSchema,
} from './types.js';

@customElement('scion-github-automation-tab')
export class ScionGithubAutomationTab extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);
  readonly _zone = new DisplayZoneController(this);

  @property({ type: String })
  projectId = '';

  @property({ type: Object })
  info: ProjectGitHubInfo | null = null;

  /** Debounce delay (ms) before calling `/api/v1/trigger-presets/compile`. */
  @property({ type: Number })
  compileDebounceMs = 300;

  @state() private enabled = false;
  @state() private triggers: TriggerDefinition[] = [];
  @state() private eventTriggers: TriggerDefinition[] = [];
  @state() private advancedTriggers: TriggerDefinition[] = [];
  @state() private agents: ProjectAgentOption[] = [];
  @state() private presetSchema: TriggerPresetSchema | null = null;
  @state() private allPresetSchemas: TriggerPresetSchema[] = [];
  @state() private sourceSettings: ProjectGitHubTriggerSettings | null = null;
  @state() private sourceSettingsLoading = false;
  @state() private sourceSettingsError: string | null = null;
  @state() private loading = false;
  @state() private error: string | null = null;

  // Add / Edit dialog state
  @state() private dialogOpen = false;
  @state() private comboboxReady = false;
  @state() private editingTrigger: TriggerDefinition | null = null;
  @state() private formName = '';
  @state() private formFields: GitHubCommandFormFields = createDefaultCommandFields();
  @state() private formActions: TriggerActionSpec[] = [createDefaultGitHubDispatchAction()];
  @state() private formSubjectMode = 'new';

  @state() private compiling = false;
  @state() private compiled: CompiledTriggerPreset | null = null;
  @state() private compileError: string | null = null;
  @state() private compileFieldErrors: Record<string, string> = {};

  @state() private saving = false;
  @state() private saveError: string | null = null;

  // Delete confirmation dialog state
  @state() private deleteTarget: TriggerDefinition | null = null;
  @state() private deleting = false;

  private nameManuallyEdited = false;
  private comboboxLoadFailed = false;
  private compileTimer: ReturnType<typeof setTimeout> | null = null;
  private compileSeq = 0;
  private lastLoadedProjectId = '';

  private boundOnFlagsChanged = (): void => {
    const next = githubTriggersEnabled();
    if (next === this.enabled) return;
    this.enabled = next;
    if (next && this.projectId && this.projectId !== this.lastLoadedProjectId) {
      void this.loadData();
    } else if (!next) {
      this.lastLoadedProjectId = '';
    }
  };

  static override styles = [
    resourceStyles,
    css`
      :host {
        display: flex;
        flex-direction: column;
        gap: 1.25rem;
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

      .card-header-left {
        display: flex;
        align-items: center;
        flex-wrap: wrap;
        gap: 0.5rem;
      }

      .card-header h2 {
        margin: 0;
        font-size: 1.0625rem;
        font-weight: 600;
        color: var(--scion-text);
      }

      .card-header-actions {
        display: flex;
        align-items: center;
        gap: 0.5rem;
      }

      .mention-chip {
        font-size: 0.75rem;
        padding: 0.125rem 0.5rem;
        border-radius: var(--scion-radius-full, 9999px);
        background: var(--scion-bg-subtle);
        color: var(--scion-text-muted);
        border: 1px solid var(--scion-border);
      }

      .mention-chip code {
        font-family: var(--scion-font-mono);
        color: var(--scion-text);
      }

      .cmd-word {
        font-family: var(--scion-font-mono);
        font-weight: 600;
        color: var(--scion-text);
      }

      .cmd-name {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }

      .chips-row {
        display: flex;
        flex-wrap: wrap;
        gap: 0.25rem;
        align-items: center;
      }

      .chip {
        display: inline-flex;
        align-items: center;
        font-size: 0.75rem;
        padding: 0.125rem 0.5rem;
        border-radius: var(--scion-radius-full, 9999px);
        background: var(--scion-bg-subtle);
        color: var(--scion-text);
        border: 1px solid var(--scion-border);
        white-space: nowrap;
      }

      .status-meta {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
        margin-top: 0.25rem;
      }

      .actions-cell {
        white-space: nowrap;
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

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFlagsChanged);
    this.enabled = githubTriggersEnabled();
    if (this.enabled && this.projectId) {
      void this.loadData();
    }
  }

  override disconnectedCallback(): void {
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.boundOnFlagsChanged);
    this.clearCompileTimer();
    this.lastLoadedProjectId = '';
    super.disconnectedCallback();
  }

  override updated(changed: Map<string, unknown>): void {
    if (
      changed.has('projectId') &&
      this.enabled &&
      this.projectId &&
      this.projectId !== this.lastLoadedProjectId
    ) {
      void this.loadData();
    }
  }

  private clearCompileTimer(): void {
    if (this.compileTimer !== null) {
      clearTimeout(this.compileTimer);
      this.compileTimer = null;
    }
  }

  async loadData(): Promise<void> {
    if (!this.enabled || !this.projectId) return;
    this.lastLoadedProjectId = this.projectId;
    this.loading = true;
    this.error = null;
    try {
      await Promise.all([
        this.loadTriggersInternal(),
        this.loadPresetSchema(),
        this.loadAgents(),
        this.loadSourceSettings(),
      ]);
    } finally {
      this.loading = false;
    }
    await this.consumeAddPresetQueryParam();
  }

  /**
   * Consumes `?add=<preset>` (used by Triggers-page create redirects to
   * `/projects/{id}/github?add=<preset>`), opens the matching command or event
   * automation add dialog, and clears `add` via `replaceUrl`. Unknown values
   * are ignored.
   */
  private async consumeAddPresetQueryParam(): Promise<void> {
    if (!this.enabled || !this.isConnected) return;
    const params = new URLSearchParams(window.location.search);
    const addPreset = params.get('add')?.trim() ?? '';
    if (!addPreset) return;

    const clearAddParam = (): void => {
      params.delete('add');
      const nextSearch = params.toString();
      const basePath = stripBasePath(window.location.pathname);
      replaceUrl(`${basePath}${nextSearch ? `?${nextSearch}` : ''}${window.location.hash}`);
    };

    if (addPreset === GITHUB_COMMAND_PRESET_ID) {
      this.openAddDialog();
      clearAddParam();
      return;
    }

    if (isGitHubEventPresetId(addPreset)) {
      await this.updateComplete;
      if (!this.isConnected) return;
      const eventsEl = this.shadowRoot?.querySelector(
        '[data-testid="github-event-automations"]'
      ) as ScionGithubEventAutomations | null;
      if (!eventsEl) return;
      eventsEl.openAddDialog(addPreset);
      clearAddParam();
    }
  }

  private async loadSourceSettings(): Promise<void> {
    if (!this.enabled || !this.projectId) return;
    this.sourceSettingsLoading = true;
    this.sourceSettingsError = null;
    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/trigger-sources/github`,
        { suppressAccessDeniedToast: true }
      );
      if (!this.isConnected) return;
      if (res.status === 404) {
        this.sourceSettings = null;
        return;
      }
      if (!res.ok) {
        this.sourceSettingsError = await extractApiError(res, `HTTP ${res.status}`);
        return;
      }
      const data = (await res.json()) as ProjectGitHubTriggerSettings;
      if (!this.isConnected) return;
      this.sourceSettings = data;
      this.dispatchEvent(
        new CustomEvent<{ settings: ProjectGitHubTriggerSettings }>(
          'github-trigger-settings-changed',
          {
            detail: { settings: data },
            bubbles: true,
            composed: true,
          }
        )
      );
    } catch (err) {
      if (!this.isConnected) return;
      this.sourceSettingsError =
        err instanceof Error ? err.message : 'Failed to load unmatched-command settings';
    } finally {
      this.sourceSettingsLoading = false;
    }
  }

  private async loadTriggersInternal(): Promise<void> {
    if (!this.enabled || !this.projectId) return;
    try {
      const items = await paginateAll<TriggerDefinition>({
        path: `/api/v1/projects/${encodeURIComponent(this.projectId)}/triggers`,
        pageSize: 100,
        parsePage: (raw) => {
          const data = raw as ListTriggersResponse;
          const pageItems = Array.isArray(data.triggers) ? data.triggers : [];
          return data.nextCursor
            ? { items: pageItems, nextCursor: data.nextCursor }
            : { items: pageItems };
        },
      });
      this.triggers = items.filter(isGitHubCommandTrigger);
      this.eventTriggers = items.filter(isGitHubEventAutomationTrigger);
      this.advancedTriggers = items.filter(isAdvancedGitHubRule);
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Failed to load GitHub commands';
    }
  }

  private async loadPresetSchema(): Promise<void> {
    if (!this.enabled) return;
    try {
      const res = await apiFetch('/api/v1/trigger-presets?source=github');
      if (!res.ok) return;
      const presets = (await res.json()) as TriggerPresetSchema[];
      if (Array.isArray(presets)) {
        this.allPresetSchemas = presets;
        this.presetSchema = presets.find((p) => p.id === GITHUB_COMMAND_PRESET_ID) ?? null;
        if (this.dialogOpen) {
          this.ensureComboboxLoaded();
        }
      }
    } catch {
      // Non-fatal: built-in defaults remain usable if schema fetch fails.
    }
  }

  private async loadAgents(): Promise<void> {
    if (!this.enabled || !this.projectId) return;
    try {
      const items = await paginateAll<ProjectAgentOption>({
        path: `/api/v1/projects/${encodeURIComponent(this.projectId)}/agents`,
        pageSize: 100,
        parsePage: (raw) => {
          const data = raw as {
            agents?: Array<{ id: string; name: string; status?: string }>;
            nextCursor?: string;
          };
          const pageItems = Array.isArray(data.agents)
            ? data.agents.map((a) =>
                a.status !== undefined
                  ? { id: a.id, name: a.name, status: a.status }
                  : { id: a.id, name: a.name }
              )
            : [];
          return data.nextCursor
            ? { items: pageItems, nextCursor: data.nextCursor }
            : { items: pageItems };
        },
      });
      if (!this.isConnected) return;
      this.agents = items;
    } catch {
      // Non-fatal: action editor falls back to free-text agent input.
    }
  }

  openAddDialog(): void {
    this.clearCompileTimer();
    this.compileSeq++;
    this.editingTrigger = null;
    this.formFields = createDefaultCommandFields();
    this.formName = '';
    this.nameManuallyEdited = false;
    this.formActions = [createDefaultGitHubDispatchAction()];
    this.formSubjectMode = 'new';
    this.compiled = null;
    this.compiling = false;
    this.compileError = null;
    this.compileFieldErrors = {};
    this.saveError = null;
    this.dialogOpen = true;
    this.ensureComboboxLoaded();
  }

  openEditDialog(tr: TriggerDefinition): void {
    this.clearCompileTimer();
    this.compileSeq++;
    const parsed = parseGitHubCommandForm(tr.match.form);
    this.editingTrigger = tr;
    this.formFields = parsed ? { ...parsed.fields } : createDefaultCommandFields();
    this.formName = tr.name;
    this.nameManuallyEdited = true;
    const existingActions = getTriggerActions(tr);
    this.formActions =
      existingActions.length > 0
        ? existingActions.map((a) => ({ ...a }))
        : [createDefaultGitHubDispatchAction()];
    this.formSubjectMode = tr.subject.mode || 'new';
    // Preserve the stored compiled match/form until the user edits preset fields
    // or explicitly clicks Recompile (R1: a rename-only save must not silently
    // migrate a drifted preset version).
    const storedRules =
      tr.match.rules && tr.match.rules.length > 0
        ? tr.match.rules.map((r) => ({ dialect: r.dialect, expr: r.expr }))
        : tr.match.expr
          ? [{ dialect: tr.match.dialect || 'cel', expr: tr.match.expr }]
          : [];
    const storedSubject: CompiledTriggerPreset['subject'] = {
      mode: tr.subject.mode || 'new',
    };
    if (tr.subject.expr) storedSubject.expr = tr.subject.expr;
    if (tr.subject.coalesce_window) storedSubject.coalesce_window = tr.subject.coalesce_window;
    const storedForm: CompiledTriggerPreset['form'] =
      tr.match.form && typeof tr.match.form === 'object'
        ? (JSON.parse(JSON.stringify(tr.match.form)) as CompiledTriggerPreset['form'])
        : { preset: GITHUB_COMMAND_PRESET_ID, version: 1, fields: { ...this.formFields } };
    this.compiled = {
      match: {
        types: [...(tr.match.types ?? [])],
        rules: storedRules,
      },
      subject: storedSubject,
      form: storedForm,
    };
    this.compiling = false;
    this.compileError = null;
    this.compileFieldErrors = {};
    this.saveError = null;
    this.dialogOpen = true;
    this.ensureComboboxLoaded();
  }

  private get commandOptionSource(): string {
    return this.presetSchema?.fields.find((f) => f.name === 'command')?.options?.source ?? '';
  }

  private ensureComboboxLoaded(): void {
    if (this.comboboxReady || this.comboboxLoadFailed || !this.commandOptionSource) return;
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

  private closeDialog(): void {
    this.clearCompileTimer();
    this.dialogOpen = false;
    this.editingTrigger = null;
  }

  private updateFields(patch: Partial<GitHubCommandFormFields>): void {
    this.formFields = { ...this.formFields, ...patch };
    if (patch.command !== undefined && !this.nameManuallyEdited && !this.editingTrigger) {
      const word = normalizeCommandWord(patch.command);
      this.formName = word ? `github-${word}` : '';
    }
    this.scheduleCompile();
  }

  private toggleAssociation(assoc: string, checked: boolean): void {
    const current = new Set(this.formFields.allowed_associations);
    if (checked) {
      current.add(assoc);
    } else {
      current.delete(assoc);
    }
    const ordered = AUTHOR_ASSOCIATIONS.filter((a) => current.has(a));
    this.updateFields({ allowed_associations: ordered });
  }

  private scheduleCompile(): void {
    this.clearCompileTimer();
    this.compileSeq++;
    const word = normalizeCommandWord(this.formFields.command);
    if (!word) {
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

  async runCompile(): Promise<void> {
    if (!this.enabled) return;
    const word = normalizeCommandWord(this.formFields.command);
    if (!word) {
      this.compiled = null;
      this.compiling = false;
      return;
    }
    const seq = ++this.compileSeq;
    this.compiling = true;
    this.compileError = null;
    this.compileFieldErrors = {};

    const payload = {
      preset: GITHUB_COMMAND_PRESET_ID,
      fields: {
        command: word,
        on: this.formFields.on,
        allowed_associations: [...this.formFields.allowed_associations],
        allow_bots: this.formFields.allow_bots,
        include_review_comments: this.formFields.include_review_comments,
        include_forks: this.formFields.include_forks,
        include_body: this.formFields.include_body,
      },
    };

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
      this.compileError = null;
      this.compileFieldErrors = {};
    } catch (err) {
      if (seq !== this.compileSeq) return;
      this.compiled = null;
      this.compileError = err instanceof Error ? err.message : 'Failed to compile command preset';
    } finally {
      if (seq === this.compileSeq) {
        this.compiling = false;
      }
    }
  }

  private async submitForm(): Promise<void> {
    if (!this.enabled || !this.projectId || !this.compiled) return;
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
    try {
      const basePath = `/api/v1/projects/${encodeURIComponent(this.projectId)}/triggers`;
      let url = basePath;
      let method: 'POST' | 'PATCH' = 'POST';
      let body: Record<string, unknown>;

      if (this.editingTrigger) {
        url = `${basePath}/${encodeURIComponent(this.editingTrigger.id)}`;
        method = 'PATCH';
        body = buildGitHubCommandPatchRequest({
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
        body = buildGitHubCommandCreateRequest({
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
      this.closeDialog();
      await this.loadTriggersInternal();
    } catch (err) {
      this.saveError = err instanceof Error ? err.message : 'Failed to save command';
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
      await this.loadTriggersInternal();
    } catch (err) {
      this.error = err instanceof Error ? err.message : `Failed to ${verb} command`;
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
      await this.loadTriggersInternal();
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Failed to delete command';
    } finally {
      this.deleting = false;
    }
  }

  private formatAppliesTo(on: CommandOnTarget): string {
    switch (on) {
      case 'issue':
        return 'Issues';
      case 'any':
        return 'PRs & issues';
      case 'pull_request':
      default:
        return 'Pull requests';
    }
  }

  private renderWhoCell(fields: GitHubCommandFormFields) {
    const sorted = [...fields.allowed_associations].sort();
    const defaultSorted = [...DEFAULT_ALLOWED_ASSOCIATIONS].sort();
    const isDefaultMembers =
      sorted.length === defaultSorted.length && sorted.every((v, i) => v === defaultSorted[i]);

    return html`
      <div class="chips-row">
        ${isDefaultMembers
          ? html`<span class="chip">members+</span>`
          : fields.allowed_associations.map((a) => html`<span class="chip">${a}</span>`)}
        ${fields.allow_bots ? html`<span class="chip">bots</span>` : nothing}
        ${fields.include_forks ? html`<span class="chip">forks</span>` : nothing}
      </div>
    `;
  }

  private renderWhatHappensCell(tr: TriggerDefinition) {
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
    if (first.type === 'github.comment') {
      return html`Comment${extra}`;
    }
    return html`${first.type}${extra}`;
  }

  private renderAgentPerPrCell(tr: TriggerDefinition) {
    if (!getTriggerActions(tr).some((a) => a.type === 'dispatch_agent')) {
      return html`—`;
    }
    const mode = tr.subject?.mode || 'new';
    if (mode === 'reuse') {
      return html`<strong>reuse one</strong>`;
    }
    if (mode === 'skip') {
      return html`skip if active`;
    }
    return html`new each time`;
  }

  private renderCommandDialog() {
    const isEdit = Boolean(this.editingTrigger);
    const editingForm = this.editingTrigger
      ? parseGitHubCommandForm(this.editingTrigger.match.form)
      : null;
    const activeFormVersion = this.compiled?.form.version ?? editingForm?.version;
    const versionDrift = Boolean(
      isEdit &&
      activeFormVersion !== undefined &&
      this.presetSchema &&
      activeFormVersion !== this.presetSchema.version
    );
    const wideningReasons = computeWideningReasons(this.formFields, this.formActions);
    const canSave =
      !this.saving &&
      !this.compiling &&
      Boolean(this.compiled) &&
      Boolean(this.formName.trim()) &&
      !hasBlankAckComment(this.formActions) &&
      Object.keys(this.compileFieldErrors).length === 0;

    return html`
      <sl-dialog
        label=${isEdit ? `Edit command — /${this.formFields.command}` : 'Add command'}
        ?open=${this.dialogOpen}
        data-testid="command-dialog"
        style="--width: 44rem;"
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.closeDialog();
        }}
      >
        <div class="dialog-form">
          ${versionDrift
            ? html`
                <sl-alert variant="warning" open data-testid="preset-version-drift-alert">
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  This command was compiled with preset v${editingForm?.version} (current:
                  v${this.presetSchema?.version}).
                  <sl-button
                    size="small"
                    variant="default"
                    data-testid="recompile-preset-btn"
                    style="margin-left: 0.5rem;"
                    @click=${() => void this.runCompile()}
                  >
                    Recompile
                  </sl-button>
                </sl-alert>
              `
            : nothing}

          <div class="field-grid">
            <div class="field-group">
              ${this.dialogOpen && this.comboboxReady && this.commandOptionSource
                ? html`
                    <scion-github-options-combobox
                      label="Command"
                      placeholder="review"
                      helpText="Command word without leading slash (e.g. review, fix, plan)."
                      ?required=${true}
                      .projectId=${this.projectId}
                      .optionSource=${this.commandOptionSource}
                      .value=${this.formFields.command}
                      data-testid="command-input"
                      @sl-input=${(e: Event) => {
                        const val = (e.target as HTMLInputElement).value;
                        this.updateFields({ command: val });
                      }}
                    ></scion-github-options-combobox>
                  `
                : html`
                    <sl-input
                      label="Command"
                      size="small"
                      placeholder="review"
                      help-text="Command word without leading slash (e.g. review, fix, plan)."
                      required
                      .value=${this.formFields.command}
                      data-testid="command-input"
                      @sl-input=${(e: Event) => {
                        const val = (e.target as HTMLInputElement).value;
                        this.updateFields({ command: val });
                      }}
                    ></sl-input>
                  `}
              ${this.compileFieldErrors['command']
                ? html`<div class="field-error" data-testid="command-field-error">
                    ${this.compileFieldErrors['command']}
                  </div>`
                : nothing}
            </div>

            <sl-input
              label="Trigger name"
              size="small"
              placeholder="github-review"
              help-text="Unique name for this trigger in the project."
              required
              .value=${this.formName}
              data-testid="command-name-input"
              @sl-input=${(e: Event) => {
                this.nameManuallyEdited = true;
                this.formName = (e.target as HTMLInputElement).value;
              }}
            ></sl-input>
          </div>

          <div class="field-group">
            <sl-radio-group
              label="Applies to"
              size="small"
              .value=${this.formFields.on}
              data-testid="command-on-group"
              @sl-change=${(e: Event) => {
                const val = (e.target as HTMLInputElement).value as CommandOnTarget;
                this.updateFields({ on: val });
              }}
            >
              <sl-radio-button value="pull_request">Pull requests</sl-radio-button>
              <sl-radio-button value="issue">Issues</sl-radio-button>
              <sl-radio-button value="any">Both</sl-radio-button>
            </sl-radio-group>
            ${this.compileFieldErrors['on']
              ? html`<div class="field-error">${this.compileFieldErrors['on']}</div>`
              : nothing}
          </div>

          <div class="field-group">
            <span class="field-label">Who may trigger</span>
            <div class="assoc-grid" data-testid="command-associations">
              ${AUTHOR_ASSOCIATIONS.map(
                (assoc) => html`
                  <sl-checkbox
                    size="small"
                    ?checked=${this.formFields.allowed_associations.includes(assoc)}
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
              ? html`<div class="field-error">
                  ${this.compileFieldErrors['allowed_associations']}
                </div>`
              : nothing}
          </div>

          <div class="toggles-row">
            <sl-checkbox
              size="small"
              ?checked=${this.formFields.allow_bots}
              data-testid="command-allow-bots"
              @sl-change=${(e: Event) => {
                this.updateFields({ allow_bots: (e.target as HTMLInputElement).checked });
              }}
            >
              Allow bots
            </sl-checkbox>
            ${this.formFields.on !== 'issue'
              ? html`
                  <sl-checkbox
                    size="small"
                    ?checked=${this.formFields.include_review_comments}
                    data-testid="command-include-review-comments"
                    @sl-change=${(e: Event) => {
                      this.updateFields({
                        include_review_comments: (e.target as HTMLInputElement).checked,
                      });
                    }}
                  >
                    Include review comments
                  </sl-checkbox>
                  <sl-checkbox
                    size="small"
                    ?checked=${this.formFields.include_forks}
                    data-testid="command-include-forks"
                    @sl-change=${(e: Event) => {
                      this.updateFields({
                        include_forks: (e.target as HTMLInputElement).checked,
                      });
                    }}
                  >
                    Include forks
                  </sl-checkbox>
                `
              : nothing}
            <sl-checkbox
              size="small"
              ?checked=${this.formFields.include_body}
              data-testid="command-include-body"
              @sl-change=${(e: Event) => {
                this.updateFields({ include_body: (e.target as HTMLInputElement).checked });
              }}
            >
              Include body
            </sl-checkbox>
          </div>

          <div class="section-divider">
            <scion-trigger-action-editor
              .actions=${this.formActions}
              .agents=${this.agents}
              .subjectMode=${this.formSubjectMode}
              .sourceKind=${GITHUB_SOURCE_KIND}
              .multiActionEnabled=${true}
              data-testid="command-action-editor"
              @actions-changed=${(e: CustomEvent<{ actions: TriggerActionSpec[] }>) => {
                this.formActions = e.detail.actions;
              }}
            ></scion-trigger-action-editor>
            <scion-github-action-options
              .actions=${this.formActions}
              .agents=${this.agents}
              .subjectMode=${this.formSubjectMode}
              .suggestedAckBody=${this.compiled?.suggested_action?.ackComment?.body ?? ''}
              data-testid="command-github-action-options"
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
                    data-testid="command-subject-mode"
                    @sl-change=${(e: Event) => {
                      this.formSubjectMode = (e.target as HTMLInputElement).value;
                    }}
                  >
                    <sl-radio-button value="new">New each time</sl-radio-button>
                    <sl-radio-button value="reuse">Reuse one</sl-radio-button>
                  </sl-radio-group>
                  <span class="field-help">
                    "Reuse one" delivers follow-up invocations on the same PR/issue to the existing
                    agent.
                  </span>
                </div>
              `
            : nothing}
          ${wideningReasons.length > 0
            ? html`
                <sl-alert variant="warning" open data-testid="widening-warning">
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  <strong>Widened eligibility</strong>
                  <ul class="widening-list">
                    ${wideningReasons.map((r) => html`<li>${r}</li>`)}
                  </ul>
                </sl-alert>
              `
            : nothing}

          <div class="fires-on-banner" data-testid="fires-on-summary">
            <strong>Fires on:</strong>
            ${buildCommandFiresOnSentence(this.formFields, this.info?.app.slug)}
          </div>

          ${this.compiled
            ? html`
                <sl-details summary="Show compiled rule (CEL)" data-testid="compiled-rule-details">
                  <scion-trigger-where-editor
                    .rules=${this.compiled.match.rules}
                    .readonly=${true}
                  ></scion-trigger-where-editor>
                </sl-details>
              `
            : nothing}
          ${this.compileError
            ? html`
                <sl-alert variant="danger" open data-testid="compile-error">
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.compileError}
                </sl-alert>
              `
            : nothing}
          ${this.saveError
            ? html`
                <sl-alert variant="danger" open data-testid="save-error">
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
          data-testid="save-command-btn"
          @click=${() => void this.submitForm()}
        >
          ${isEdit ? 'Save changes' : 'Save'}
        </sl-button>
      </sl-dialog>
    `;
  }

  private renderDeleteDialog() {
    const target = this.deleteTarget;
    const parsed = target ? parseGitHubCommandForm(target.match.form) : null;
    const label = parsed?.fields.command ? `/${parsed.fields.command}` : target?.name || '';
    return html`
      <sl-dialog
        label="Delete command"
        ?open=${Boolean(target)}
        data-testid="delete-command-dialog"
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.deleteTarget = null;
        }}
      >
        <p>Delete command <strong>${label}</strong> (${target?.name})? This cannot be undone.</p>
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
          data-testid="confirm-delete-command-btn"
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

    const appSlug = this.info?.app.slug || '';

    return html`
      <div class="section-card" data-testid="github-commands-section">
        <div class="card-header">
          <div class="card-header-left">
            <h2>Commands</h2>
            ${appSlug
              ? html`<span class="mention-chip"
                  >mention <code>@${appSlug} /&lt;command&gt;</code></span
                >`
              : nothing}
          </div>
          <div class="card-header-actions">
            <sl-button
              size="small"
              variant="default"
              data-testid="refresh-commands-btn"
              @click=${() => void this.loadData()}
            >
              <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
              Refresh
            </sl-button>
            <sl-button
              size="small"
              variant="primary"
              data-testid="add-command-btn"
              @click=${() => this.openAddDialog()}
            >
              <sl-icon slot="prefix" name="plus-lg"></sl-icon>
              Add command
            </sl-button>
          </div>
        </div>

        ${this.error
          ? html`
              <sl-alert variant="danger" open style="margin-bottom: 1rem;">
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${this.error}
              </sl-alert>
            `
          : nothing}
        ${this.loading
          ? html`
              <div class="loading-state">
                <sl-spinner></sl-spinner>
                <p>Loading GitHub commands...</p>
              </div>
            `
          : this.triggers.length === 0
            ? html`
                <div class="empty-state" data-testid="commands-empty-state">
                  <sl-icon name="code-slash"></sl-icon>
                  <h3>No slash commands configured</h3>
                  <p>
                    Add a command (such as <code>/review</code> or <code>/fix</code>) so comments
                    mentioning ${appSlug ? html`<code>@${appSlug}</code>` : 'the GitHub App'} can
                    start or message an agent.
                  </p>
                  <sl-button size="small" variant="primary" @click=${() => this.openAddDialog()}>
                    <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                    Add command
                  </sl-button>
                </div>
              `
            : html`
                <div class="table-container">
                  <table data-testid="commands-table">
                    <thead>
                      <tr>
                        <th>Command</th>
                        <th>Applies to</th>
                        <th>Who may trigger</th>
                        <th>What happens</th>
                        <th>Agent per PR/issue</th>
                        <th>Ack</th>
                        <th>Status</th>
                        <th></th>
                      </tr>
                    </thead>
                    <tbody>
                      ${this.triggers.map((tr) => {
                        const parsed = parseGitHubCommandForm(tr.match.form);
                        if (!parsed) return nothing;
                        const drifted = Boolean(
                          this.presetSchema && parsed.version !== this.presetSchema.version
                        );
                        return html`
                          <tr data-testid="command-row" data-command=${parsed.fields.command}>
                            <td>
                              <div class="cmd-word">/${parsed.fields.command}</div>
                              <div class="cmd-name">${tr.name}</div>
                              ${drifted
                                ? html`<sl-badge
                                    variant="warning"
                                    data-testid="preset-version-drift"
                                    >Preset updated — review</sl-badge
                                  >`
                                : nothing}
                            </td>
                            <td>${this.formatAppliesTo(parsed.fields.on)}</td>
                            <td>${this.renderWhoCell(parsed.fields)}</td>
                            <td>${this.renderWhatHappensCell(tr)}</td>
                            <td>${this.renderAgentPerPrCell(tr)}</td>
                            <td>
                              ${triggerHasAckComment(tr)
                                ? html`<sl-icon name="check-lg"></sl-icon>`
                                : '—'}
                            </td>
                            <td>
                              <sl-badge variant=${tr.status === 'active' ? 'success' : 'neutral'}>
                                ${tr.status}
                              </sl-badge>
                              ${tr.lastFireAt
                                ? html`<div class="status-meta">
                                    ${formatRelative(tr.lastFireAt)}
                                  </div>`
                                : nothing}
                            </td>
                            <td class="actions-cell">
                              <sl-button
                                size="small"
                                variant="default"
                                data-testid="edit-command-btn"
                                @click=${() => this.openEditDialog(tr)}
                              >
                                Edit
                              </sl-button>
                              <sl-button
                                size="small"
                                variant="default"
                                data-testid="toggle-command-btn"
                                @click=${() => void this.togglePauseResume(tr)}
                              >
                                ${tr.status === 'active' ? 'Pause' : 'Resume'}
                              </sl-button>
                              <sl-icon-button
                                name="trash"
                                label="Delete command"
                                data-testid="delete-command-btn"
                                @click=${() => {
                                  this.deleteTarget = tr;
                                }}
                              ></sl-icon-button>
                            </td>
                          </tr>
                        `;
                      })}
                    </tbody>
                  </table>
                </div>
              `}
      </div>

      <scion-github-event-automations
        .enabled=${this.enabled}
        .projectId=${this.projectId}
        .triggers=${this.eventTriggers}
        .agents=${this.agents}
        .presetSchemas=${this.allPresetSchemas}
        .compileDebounceMs=${this.compileDebounceMs}
        data-testid="github-event-automations"
        @triggers-changed=${() => void this.loadTriggersInternal()}
      ></scion-github-event-automations>

      <scion-github-unmatched-settings
        .projectId=${this.projectId}
        .appSlug=${appSlug}
        .settings=${this.sourceSettings}
        .loading=${this.sourceSettingsLoading}
        .loadError=${this.sourceSettingsError}
        @github-trigger-settings-changed=${(
          e: CustomEvent<{ settings: ProjectGitHubTriggerSettings }>
        ) => {
          if (e.detail?.settings) {
            this.sourceSettings = e.detail.settings;
          }
        }}
      ></scion-github-unmatched-settings>

      <scion-github-advanced-rules
        .projectId=${this.projectId}
        .rules=${this.advancedTriggers}
        .loading=${this.loading}
      ></scion-github-advanced-rules>

      ${this.renderCommandDialog()} ${this.renderDeleteDialog()}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-github-automation-tab': ScionGithubAutomationTab;
  }
}
