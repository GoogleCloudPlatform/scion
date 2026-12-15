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
 * Trigger Rules list & authoring tab (Stage 2 §9.1, GAR G7 extension points,
 * P9 action-array readiness).
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch, extractApiError } from '../../client/api.js';
import { paginateAll } from '../../client/paginate-all.js';
import { can, type Capabilities } from '../../shared/types.js';
import { DisplayZoneController } from '../../utils/display-zone-controller.js';
import { formatInstantWithZone, formatRelative } from '../../utils/time.js';
import { resourceStyles } from '../shared/resource-styles.js';
import { DialogKeyboardController } from '../shared/dialog-keyboard.js';
import './trigger-preview-dialog.js';
import {
  FALLBACK_TRIGGER_DIALECTS,
  extractTriggerWarningMessages,
  fireStatusBadgeVariant,
  formatRedactedExecSummary,
  getTriggerActions,
  hasNonCelTriggerRules,
  parseTriggerDialectCapabilities,
  parseTriggerRuleRowErrors,
  parseTriggerSubjectError,
  type ListTriggerEventsResponse,
  type ListTriggersResponse,
  type ProjectAgentOption,
  type TriggerActionSpec,
  type TriggerDefinition,
  type TriggerDialectCapability,
  type TriggerMatchRuleSpec,
  type TriggerNotifySpec,
  type TriggerRenderResponse,
  type TriggerRenderSlotResult,
  type TriggerRuleRowError,
  type WebhookEndpoint,
} from './types.js';
import {
  SOURCE_EXTENSIONS_CHANGED_EVENT,
  ensureExtensionLoaded,
  getActionEditor,
  getCreateRedirectUrl,
  getFormAuthoring,
  getManagedRuleLink,
  getRegisteredSourceKinds,
  getSourceKind,
  probeRegisteredSourceKinds,
  renderFormAuthoring,
  type FormAuthoringOutput,
  type ManagedRuleDetachConfig,
  type SourceFieldPalette,
  type SourceIdMode,
} from './source-extensions.js';
import { createDefaultMessageAction } from './action-editor.js';
import { createDefaultNotifySpec, normalizeNotifySpec } from './notify-editor.js';
import './where-editor.js';
import './action-editor.js';
import './notify-editor.js';

@customElement('scion-trigger-list')
export class ScionTriggerList extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);
  readonly _zone = new DisplayZoneController(this);

  @property({ type: String })
  projectId = '';

  @property({ type: Array })
  endpoints: WebhookEndpoint[] = [];

  @property({ type: Array })
  agents: ProjectAgentOption[] = [];

  /** Deep-link request to open the create dialog for a specific source kind. */
  @property({ type: String })
  pendingCreateSource = '';

  /** Deep-link preset ID passed to a registered source form-authoring pane. */
  @property({ type: String })
  pendingCreatePreset = '';

  /**
   * Multi-action support (P9, ptone/scion#9065 / ptone/scion#9785): sends
   * `actions[]` on POST /triggers and PATCH /triggers/{id}.
   */
  @property({ type: Boolean })
  multiActionEnabled = true;

  @state() private triggers: TriggerDefinition[] = [];
  @state() private canCreateTriggers = false;
  @state() private admittedDialects: readonly TriggerDialectCapability[] =
    FALLBACK_TRIGGER_DIALECTS;
  @state() private loading = true;
  @state() private error: string | null = null;
  @state() private saveWarnings: string[] = [];
  @state() private expandedIds = new Set<string>();

  // Create / Edit dialog state
  @state() private dialogOpen = false;
  @state() private editingTrigger: TriggerDefinition | null = null;
  @state() private testRuleTarget: TriggerDefinition | null = null;
  @state() private saving = false;
  @state() private formError: string | null = null;
  @state() private whereRowErrors: Record<number, TriggerRuleRowError> = {};
  @state() private subjectError: TriggerRuleRowError | null = null;

  @state() private formName = '';
  @state() private formDescription = '';
  @state() private formSourceKind = 'webhook';
  @state() private formSourceId = '';
  @state() private formTypes: string[] = ['webhook.received'];
  @state() private formTypeDraft = '';
  @state() private formRules: TriggerMatchRuleSpec[] = [];
  @state() private formMatchForm: unknown = undefined;
  @state() private formMatchFormDropped = false;
  @state() private formActions: TriggerActionSpec[] = [createDefaultMessageAction()];
  @state() private formSubjectMode = 'new';
  @state() private formSubjectExpr = '';
  @state() private formCoalesceWindow = '';
  @state() private formMaxFiresPerMinute = '';
  @state() private formMaxConcurrentDispatches = '';
  @state() private formNotify: TriggerNotifySpec = createDefaultNotifySpec();
  @state() private formAuthoringPane: 'form' | 'cel' = 'cel';
  @state() private formAuthoringValid = true;
  @state() private formAuthoringErrors: string[] = [];
  @state() private formPresetId = '';
  @state() private createRedirectBypassed = false;

  // Preview (render) dialog state
  @state() private previewDialogOpen = false;
  @state() private previewTrigger: TriggerDefinition | null = null;
  @state() private previewLoading = false;
  @state() private previewError: string | null = null;
  @state() private previewEventId = '';
  @state() private previewResult: TriggerRenderResponse | null = null;

  // Detach form confirmation dialog state
  @state() private detachTarget: {
    trigger: TriggerDefinition;
    detach: ManagedRuleDetachConfig;
  } | null = null;
  @state() private detaching = false;
  @state() private detachError: string | null = null;

  // Delete confirm dialog state
  @state() private deleteTarget: TriggerDefinition | null = null;
  @state() private deleting = false;

  private handledDeepLink = false;
  private dialectsRequestId = 0;
  private dialectsProjectId = '';

  private boundOnSourceExtensionsChanged = (): void => {
    this.requestUpdate();
  };

  static override styles = [
    resourceStyles,
    css`
      .toolbar {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 0.75rem;
        margin-bottom: 1rem;
      }

      .rule-name-row {
        display: flex;
        align-items: center;
        flex-wrap: wrap;
        gap: 0.375rem;
      }

      .rule-name {
        font-weight: 600;
        color: var(--scion-text);
      }

      .rule-meta {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }

      .actions-cell {
        white-space: nowrap;
      }

      .managed-edit-link {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
        color: var(--scion-primary);
        font-size: 0.8125rem;
        font-weight: 500;
        text-decoration: none;
        padding: 0 0.375rem;
        vertical-align: middle;
      }

      .managed-edit-link:hover {
        text-decoration: underline;
      }

      .create-redirect-notice {
        padding: 1rem 1.25rem;
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        display: flex;
        flex-direction: column;
        gap: 0.75rem;
      }

      .create-redirect-text {
        margin: 0;
        font-size: 0.875rem;
        color: var(--scion-text);
      }

      .create-redirect-actions {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.75rem;
      }

      .create-redirect-link {
        display: inline-flex;
        align-items: center;
        gap: 0.375rem;
        padding: 0.375rem 0.75rem;
        background: var(--scion-primary);
        color: var(--scion-surface);
        border-radius: var(--scion-radius);
        font-size: 0.8125rem;
        font-weight: 600;
        text-decoration: none;
      }

      .create-redirect-link:hover {
        opacity: 0.9;
      }

      .expand-row td {
        background: var(--scion-bg-subtle);
        padding: 1rem 1.25rem;
      }

      .detail-grid {
        display: grid;
        grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
        gap: 0.75rem;
        font-size: 0.8125rem;
      }

      .detail-label {
        font-size: 0.75rem;
        font-weight: 600;
        color: var(--scion-text-muted);
        text-transform: uppercase;
        letter-spacing: 0.04em;
        margin-bottom: 0.25rem;
      }

      .mono {
        font-family: var(--scion-font-mono);
        font-size: 0.8125rem;
      }

      .dialog-form {
        display: flex;
        flex-direction: column;
        gap: 0.875rem;
      }

      .field-grid {
        display: grid;
        grid-template-columns: 1fr 1fr;
        gap: 0.75rem;
      }

      .chips-row {
        display: flex;
        flex-wrap: wrap;
        gap: 0.375rem;
        align-items: center;
      }

      .chip-input-row {
        display: flex;
        gap: 0.5rem;
        align-items: flex-end;
      }

      .chip-input-row sl-input {
        flex: 1;
      }

      .section-divider {
        font-size: 0.8125rem;
        font-weight: 600;
        color: var(--scion-text-muted);
        border-top: 1px solid var(--scion-border);
        padding-top: 0.75rem;
      }

      .field-palette {
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        background: var(--scion-bg-subtle);
      }

      .field-palette::part(header) {
        padding: 0.5rem 0.75rem;
        font-size: 0.8125rem;
        font-weight: 600;
        color: var(--scion-text-muted);
      }

      .field-palette::part(content) {
        padding: 0.5rem 0.75rem 0.75rem;
        display: flex;
        flex-direction: column;
        gap: 0.625rem;
      }

      .inline-rule-error {
        display: flex;
        align-items: flex-start;
        gap: 0.375rem;
        font-size: 0.75rem;
        color: var(--sl-color-danger-700);
        background: var(--sl-color-danger-50);
        border: 1px solid var(--sl-color-danger-200);
        border-radius: var(--scion-radius-sm);
        padding: 0.375rem 0.5rem;
        margin-top: 0.375rem;
        white-space: pre-wrap;
        word-break: break-word;
      }

      .inline-rule-error-pos {
        font-family: var(--scion-font-mono);
        font-weight: 600;
        flex-shrink: 0;
      }

      .palette-group-label {
        font-size: 0.6875rem;
        font-weight: 600;
        text-transform: uppercase;
        letter-spacing: 0.04em;
        color: var(--scion-text-muted);
        margin-bottom: 0.25rem;
      }

      .palette-chips {
        display: flex;
        flex-wrap: wrap;
        gap: 0.375rem;
      }

      .palette-chip {
        font-family: var(--scion-font-mono);
        font-size: 0.75rem;
        line-height: 1.25;
        padding: 0.1875rem 0.5rem;
        border-radius: var(--scion-radius-sm);
        border: 1px solid var(--scion-border);
        background: var(--scion-surface);
        color: var(--scion-text);
        cursor: pointer;
      }

      .palette-chip:hover {
        border-color: var(--scion-primary);
        color: var(--scion-primary);
      }

      .preview-slot {
        padding: 0.75rem;
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
        margin-bottom: 0.75rem;
      }

      .preview-slot pre {
        margin: 0.375rem 0 0 0;
        white-space: pre-wrap;
        word-break: break-word;
        font-family: var(--scion-font-mono);
        font-size: 0.8125rem;
      }

      .var-badges {
        display: flex;
        flex-wrap: wrap;
        gap: 0.25rem;
        margin-top: 0.5rem;
      }
    `,
  ];

  override connectedCallback(): void {
    super.connectedCallback();
    window.addEventListener(SOURCE_EXTENSIONS_CHANGED_EVENT, this.boundOnSourceExtensionsChanged);
    probeRegisteredSourceKinds();
    if (this.projectId) {
      void this.loadTriggers();
      void this.loadDialects();
    }
    this.maybeOpenPendingCreate();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    window.removeEventListener(
      SOURCE_EXTENSIONS_CHANGED_EVENT,
      this.boundOnSourceExtensionsChanged
    );
  }

  override updated(changed: Map<string, unknown>): void {
    if (changed.has('projectId') && this.projectId) {
      void this.loadTriggers();
      void this.loadDialects();
    }
    if (changed.has('pendingCreateSource') || changed.has('pendingCreatePreset')) {
      this.handledDeepLink = false;
      this.maybeOpenPendingCreate();
    }
  }

  async loadDialects(): Promise<void> {
    if (!this.projectId) return;
    if (this.dialectsProjectId !== this.projectId) {
      this.dialectsProjectId = this.projectId;
      this.admittedDialects = FALLBACK_TRIGGER_DIALECTS;
    }
    const reqId = ++this.dialectsRequestId;
    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/triggers/dialects`
      );
      if (reqId !== this.dialectsRequestId) return;
      if (!res.ok) {
        this.admittedDialects = FALLBACK_TRIGGER_DIALECTS;
        return;
      }
      const data: unknown = await res.json();
      if (reqId !== this.dialectsRequestId) return;
      const parsed = parseTriggerDialectCapabilities(data);
      this.admittedDialects = parsed ?? FALLBACK_TRIGGER_DIALECTS;
    } catch {
      if (reqId !== this.dialectsRequestId) return;
      this.admittedDialects = FALLBACK_TRIGGER_DIALECTS;
    }
  }

  private maybeOpenPendingCreate(): void {
    if (this.handledDeepLink || !this.pendingCreateSource) return;
    this.handledDeepLink = true;
    this.openCreateDialog(this.pendingCreateSource, this.pendingCreatePreset);
  }

  async loadTriggers(): Promise<void> {
    if (!this.projectId) return;
    this.loading = true;
    this.error = null;
    try {
      let scopeCapabilities: Capabilities | undefined;
      let capturedCapabilities = false;
      const items = await paginateAll<TriggerDefinition>({
        path: `/api/v1/projects/${encodeURIComponent(this.projectId)}/triggers`,
        pageSize: 100,
        parsePage: (raw) => {
          const data = raw as ListTriggersResponse;
          if (!capturedCapabilities) {
            capturedCapabilities = true;
            scopeCapabilities = data._capabilities;
          }
          const pageItems = Array.isArray(data.triggers) ? data.triggers : [];
          return data.nextCursor
            ? { items: pageItems, nextCursor: data.nextCursor }
            : { items: pageItems };
        },
      });
      this.triggers = items;
      const canCreate = scopeCapabilities ? can(scopeCapabilities, 'create') : true;
      this.canCreateTriggers = canCreate;
      this.dispatchEvent(
        new CustomEvent<{ triggers: TriggerDefinition[]; canCreate: boolean }>('triggers-loaded', {
          detail: { triggers: items, canCreate },
          bubbles: true,
          composed: true,
        })
      );
    } catch (err) {
      this.canCreateTriggers = false;
      this.error = err instanceof Error ? err.message : 'Failed to load triggers';
      this.dispatchEvent(
        new CustomEvent<{ triggers: TriggerDefinition[]; canCreate: boolean }>('triggers-loaded', {
          detail: { triggers: this.triggers, canCreate: false },
          bubbles: true,
          composed: true,
        })
      );
    } finally {
      this.loading = false;
    }
  }

  private sourceIdModeFor(kind: string): SourceIdMode {
    if (kind === 'webhook') return 'endpoint';
    const reg = getSourceKind(kind);
    if (reg) return reg.sourceIdMode;
    // Unregistered non-webhook kinds default to 'none' (empty source.id) so
    // app-shaped sources work even if only form-authoring was registered.
    return 'none';
  }

  private handleSourceKindChange(nextKind: string): void {
    const kind = nextKind.trim() || 'webhook';
    this.formSourceKind = kind;
    this.createRedirectBypassed = false;
    const mode = this.sourceIdModeFor(kind);
    if (mode === 'none') {
      this.formSourceId = '';
    } else if (mode === 'endpoint' && !this.formSourceId) {
      this.formSourceId = this.endpoints[0]?.id ?? '';
    }
    if (!this.editingTrigger) {
      const reg = getSourceKind(kind);
      if (kind === 'webhook') {
        this.formTypes = ['webhook.received'];
      } else if (reg?.defaultTypes) {
        this.formTypes = [...reg.defaultTypes];
      } else {
        this.formTypes = [];
      }
    }
    const kindReg = getSourceKind(kind);
    if (kindReg?.load) {
      void ensureExtensionLoaded(kindReg)
        .then(() => this.requestUpdate())
        .catch(() => {
          // Evicted on failure; retryable.
        });
    }
    const ext = getFormAuthoring(kind);
    this.formAuthoringPane = ext && !this.hasNonCelRules ? 'form' : 'cel';
    this.formAuthoringValid = true;
    this.formAuthoringErrors = [];
    if (ext) {
      void ensureExtensionLoaded(ext)
        .then(() => this.requestUpdate())
        .catch(() => {
          // Evicted on failure; retryable.
        });
    }
  }

  openCreateDialog(sourceKind = 'webhook', presetId = ''): void {
    this.editingTrigger = null;
    this.formName = '';
    this.formDescription = '';
    this.formSourceKind = sourceKind || 'webhook';
    const mode = this.sourceIdModeFor(this.formSourceKind);
    this.formSourceId = mode === 'endpoint' ? (this.endpoints[0]?.id ?? '') : '';
    const kindReg = getSourceKind(this.formSourceKind);
    this.formTypes =
      this.formSourceKind === 'webhook'
        ? ['webhook.received']
        : kindReg?.defaultTypes
          ? [...kindReg.defaultTypes]
          : [];
    this.formTypeDraft = '';
    this.formRules = [];
    this.formMatchForm = undefined;
    this.formMatchFormDropped = false;
    this.formActions = [createDefaultMessageAction()];
    this.formSubjectMode = 'new';
    this.formSubjectExpr = '';
    this.formCoalesceWindow = '';
    this.formMaxFiresPerMinute = '';
    this.formMaxConcurrentDispatches = '';
    this.formNotify = createDefaultNotifySpec();
    this.formPresetId = presetId;
    this.createRedirectBypassed = false;
    this.formError = null;
    this.whereRowErrors = {};
    this.subjectError = null;
    this.formAuthoringValid = true;
    this.formAuthoringErrors = [];

    if (kindReg?.load) {
      void ensureExtensionLoaded(kindReg)
        .then(() => this.requestUpdate())
        .catch(() => {
          // Evicted on failure; retryable.
        });
    }
    const formExt = getFormAuthoring(this.formSourceKind);
    this.formAuthoringPane = formExt ? 'form' : 'cel';
    if (formExt) {
      void ensureExtensionLoaded(formExt)
        .then(() => this.requestUpdate())
        .catch(() => {
          // Evicted on failure; retryable.
        });
    }
    this.dialogOpen = true;
  }

  private openEditDialog(tr: TriggerDefinition): void {
    this.editingTrigger = tr;
    this.formName = tr.name;
    this.formDescription = tr.description ?? '';
    this.formSourceKind = tr.source.kind;
    this.formSourceId = tr.source.id;
    this.formTypes = [...(tr.match.types ?? [])];
    this.formTypeDraft = '';
    this.formRules = (tr.match.rules ?? []).map((r) => ({ ...r }));
    this.formMatchForm = tr.match.form;
    this.formMatchFormDropped = false;
    const actions = getTriggerActions(tr);
    this.formActions =
      actions.length > 0 ? actions.map((a) => ({ ...a })) : [createDefaultMessageAction()];
    this.formSubjectMode = tr.subject.mode || 'new';
    this.formSubjectExpr = tr.subject.expr ?? '';
    this.formCoalesceWindow = tr.subject.coalesce_window ?? '';
    this.formMaxFiresPerMinute = tr.maxFiresPerMinute ? String(tr.maxFiresPerMinute) : '';
    this.formMaxConcurrentDispatches = tr.maxConcurrentDispatches
      ? String(tr.maxConcurrentDispatches)
      : '';
    this.formNotify = normalizeNotifySpec(tr.notify);
    this.formPresetId = '';
    this.formError = null;
    this.whereRowErrors = {};
    this.subjectError = null;
    this.formAuthoringValid = true;
    this.formAuthoringErrors = [];

    const formExt = getFormAuthoring(this.formSourceKind);
    // J16c (mixed-rule-arrays §11.3): form pane is available only when every
    // stored element is 'cel'. With any non-cel element, open the list editor
    // and keep match.form intact unless a row is edited.
    this.formAuthoringPane = formExt && tr.match.form && !this.hasNonCelRules ? 'form' : 'cel';
    if (formExt) {
      void ensureExtensionLoaded(formExt)
        .then(() => this.requestUpdate())
        .catch(() => {
          // Evicted on failure; retryable.
        });
    }
    this.dialogOpen = true;
  }

  private handleFormAuthoringOutput(out: FormAuthoringOutput): void {
    // J16c defense-in-depth: never let form authoring overwrite rules when
    // non-cel elements are present.
    if (this.hasNonCelRules) {
      return;
    }
    this.formAuthoringValid = out.valid !== false;
    this.formAuthoringErrors = Array.isArray(out.errors) ? [...out.errors] : [];
    // O-C: never apply types, rules, form, subject, or suggested actions from
    // an invalid form output so switching to CEL cannot save stale invalid state.
    if (!this.formAuthoringValid) {
      return;
    }
    this.formTypes = [...out.types];
    this.formRules = out.rules.map((r) => ({ ...r }));
    this.formMatchForm = out.form;
    this.formMatchFormDropped = false;
    if (out.subject) {
      this.formSubjectMode = out.subject.mode || 'new';
      this.formSubjectExpr = out.subject.expr ?? '';
      this.formCoalesceWindow = out.subject.coalesceWindow ?? '';
    }
    if (out.suggestedActions && out.suggestedActions.length > 0 && !this.editingTrigger) {
      this.formActions = out.suggestedActions.map((a) => ({ ...a }));
    }
  }

  private handleWhereRulesChanged(rules: TriggerMatchRuleSpec[]): void {
    this.formRules = rules;
    // S3 §9.2: editing any CEL row drops the form representation.
    if (this.formMatchForm !== undefined && this.formMatchForm !== null) {
      this.formMatchForm = null;
      this.formMatchFormDropped = true;
    }
  }

  private addTypeChip(): void {
    const val = this.formTypeDraft.trim();
    if (!val) return;
    if (!this.formTypes.includes(val)) {
      this.formTypes = [...this.formTypes, val];
    }
    this.formTypeDraft = '';
  }

  private removeTypeChip(typeVal: string): void {
    this.formTypes = this.formTypes.filter((t) => t !== typeVal);
  }

  private addPaletteEventType(eventType: string): void {
    const val = eventType.trim();
    if (!val || this.formTypes.includes(val)) return;
    this.formTypes = [...this.formTypes, val];
  }

  private insertPaletteFieldPath(path: string): void {
    const token = path.trim();
    if (!token) return;
    const next = this.formRules.map((r) => ({ ...r }));
    let targetIdx = -1;
    for (let i = next.length - 1; i >= 0; i--) {
      const dialect = next[i].dialect;
      if (!dialect || dialect === 'cel') {
        targetIdx = i;
        break;
      }
    }
    if (targetIdx >= 0) {
      const existing = next[targetIdx].expr;
      const sep = existing.length === 0 || /\s$/.test(existing) ? '' : ' ';
      next[targetIdx] = {
        dialect: next[targetIdx].dialect || 'cel',
        expr: `${existing}${sep}${token}`,
      };
    } else {
      next.push({ dialect: 'cel', expr: token });
    }
    this.handleWhereRulesChanged(next);
  }

  /**
   * Renders the interim provider-neutral field palette in Advanced (CEL) mode
   * when the selected source kind declares `fieldPalette`. Chips insert text
   * only (no validation, completion, or dialect logic).
   */
  private renderFieldPalette(palette: SourceFieldPalette | undefined) {
    if (!palette) return nothing;
    const eventTypes = palette.eventTypes ?? [];
    const facts = palette.facts ?? [];
    const attributes = palette.attributes ?? [];
    const lists = palette.lists ?? [];
    if (
      eventTypes.length === 0 &&
      facts.length === 0 &&
      attributes.length === 0 &&
      lists.length === 0
    ) {
      return nothing;
    }

    return html`
      <sl-details
        class="field-palette"
        summary="Available fields"
        data-field-palette
        @sl-show=${(e: Event) => e.stopPropagation()}
        @sl-after-show=${(e: Event) => e.stopPropagation()}
        @sl-hide=${(e: Event) => e.stopPropagation()}
        @sl-after-hide=${(e: Event) => e.stopPropagation()}
      >
        ${eventTypes.length > 0
          ? html`
              <div data-field-palette-group="event-types">
                <div class="palette-group-label">Event Types</div>
                <div class="palette-chips">
                  ${eventTypes.map(
                    (et) => html`
                      <button
                        type="button"
                        class="palette-chip"
                        data-palette-event-type=${et}
                        @click=${() => this.addPaletteEventType(et)}
                      >
                        ${et}
                      </button>
                    `
                  )}
                </div>
              </div>
            `
          : nothing}
        ${facts.length > 0
          ? html`
              <div data-field-palette-group="facts">
                <div class="palette-group-label">Typed Facts</div>
                <div class="palette-chips">
                  ${facts.map(
                    (field) => html`
                      <button
                        type="button"
                        class="palette-chip"
                        title=${field.description ?? ''}
                        data-palette-field-path=${field.path}
                        @click=${() => this.insertPaletteFieldPath(field.path)}
                      >
                        ${field.path}
                      </button>
                    `
                  )}
                </div>
              </div>
            `
          : nothing}
        ${attributes.length > 0
          ? html`
              <div data-field-palette-group="attributes">
                <div class="palette-group-label">Attributes</div>
                <div class="palette-chips">
                  ${attributes.map(
                    (field) => html`
                      <button
                        type="button"
                        class="palette-chip"
                        title=${field.description ?? ''}
                        data-palette-field-path=${field.path}
                        @click=${() => this.insertPaletteFieldPath(field.path)}
                      >
                        ${field.path}
                      </button>
                    `
                  )}
                </div>
              </div>
            `
          : nothing}
        ${lists.length > 0
          ? html`
              <div data-field-palette-group="lists">
                <div class="palette-group-label">Lists</div>
                <div class="palette-chips">
                  ${lists.map(
                    (field) => html`
                      <button
                        type="button"
                        class="palette-chip"
                        title=${field.description ?? ''}
                        data-palette-field-path=${field.path}
                        @click=${() => this.insertPaletteFieldPath(field.path)}
                      >
                        ${field.path}
                      </button>
                    `
                  )}
                </div>
              </div>
            `
          : nothing}
      </sl-details>
    `;
  }

  private isReadOnlyActionType(type: string | undefined): boolean {
    if (type === 'message' || type === 'dispatch_agent') return false;
    if (type && type !== 'exec' && getActionEditor(type)) return false;
    return true;
  }

  private get hasReadOnlyActions(): boolean {
    return this.formActions.some((a) => this.isReadOnlyActionType(a.type));
  }

  private get hasNonCelRules(): boolean {
    return hasNonCelTriggerRules(this.formRules);
  }

  private get activeAuthoringPane(): 'form' | 'cel' {
    return getFormAuthoring(this.formSourceKind) &&
      this.formAuthoringPane === 'form' &&
      !this.hasNonCelRules
      ? 'form'
      : 'cel';
  }

  private buildDiffPatchBody(
    orig: TriggerDefinition,
    effectiveSourceId: string,
    matchPayload: Record<string, unknown>,
    subjectPayload: Record<string, unknown>
  ): Record<string, unknown> {
    const body: Record<string, unknown> = {
      expectedRevision: orig.revision,
    };

    const nextName = this.formName.trim();
    if (nextName !== orig.name) {
      body['name'] = nextName;
    }

    const nextDesc = this.formDescription.trim();
    if (nextDesc !== (orig.description ?? '').trim()) {
      body['description'] = nextDesc;
    }

    if (this.formSourceKind !== orig.source.kind || effectiveSourceId !== orig.source.id) {
      body['source'] = {
        kind: this.formSourceKind,
        id: effectiveSourceId,
      };
    }

    const origTypes = orig.match.types ?? [];
    const origRules = orig.match.rules ?? [];
    const typesChanged = !canonicalDeepEqual(this.formTypes, origTypes);
    const rulesChanged = !canonicalDeepEqual(this.formRules, origRules);
    const formChanged =
      this.formMatchFormDropped ||
      !canonicalDeepEqual(this.formMatchForm ?? null, orig.match.form ?? null);
    if (typesChanged || rulesChanged || formChanged) {
      body['match'] = matchPayload;
    }

    const origMode = orig.subject.mode || 'new';
    const origExpr = orig.subject.expr ?? '';
    const origWindow = orig.subject.coalesce_window ?? '';
    const nextMode = this.formSubjectMode || 'new';
    const nextExpr = this.formSubjectExpr.trim();
    const nextWindow = nextMode === 'reuse' ? this.formCoalesceWindow.trim() : '';
    if (nextMode !== origMode || nextExpr !== origExpr || !durationsEqual(nextWindow, origWindow)) {
      body['subject'] = subjectPayload;
    }

    const origActions = getTriggerActions(orig);
    const actionsChanged = !canonicalDeepEqual(this.formActions, origActions, {
      stripFalsyDefaults: true,
    });
    const firstAction = this.formActions[0];
    if (actionsChanged) {
      // P9 HOOK (ptone/scion#9065): when multiActionEnabled is true, send `actions[]`,
      // preserving read-only/exec rows unchanged (O1 default-safety).
      if (this.multiActionEnabled) {
        if (!this.hasReadOnlyActions) {
          body['actions'] = this.formActions.map((a) => this.sanitizeActionForSave(a));
        }
      } else if (firstAction && !this.isReadOnlyActionType(firstAction.type)) {
        body['action'] = this.sanitizeActionForSave(firstAction);
      }
    }

    // O2: allow clearing limits back to 0 when the user empties the input.
    const rawFpm = this.formMaxFiresPerMinute.trim();
    const nextFpm = rawFpm === '' ? 0 : parseInt(rawFpm, 10);
    if (Number.isFinite(nextFpm) && nextFpm >= 0 && nextFpm !== (orig.maxFiresPerMinute ?? 0)) {
      body['maxFiresPerMinute'] = nextFpm;
    }

    const hasDispatchAction = this.formActions.some((a) => a.type === 'dispatch_agent');
    const rawConc = this.formMaxConcurrentDispatches.trim();
    const nextConc = rawConc === '' ? 0 : parseInt(rawConc, 10);
    if (
      Number.isFinite(nextConc) &&
      nextConc >= 0 &&
      hasDispatchAction &&
      nextConc !== (orig.maxConcurrentDispatches ?? 0)
    ) {
      body['maxConcurrentDispatches'] = nextConc;
    }

    const nextNotify = normalizeNotifySpec(this.formNotify);
    const origNotify = normalizeNotifySpec(orig.notify);
    if (!canonicalDeepEqual(nextNotify, origNotify)) {
      body['notify'] = this.buildNotifyPayload(this.formNotify, true);
    }

    return body;
  }

  /**
   * Builds a Hub-compatible TriggerNotifySpec / TriggerNotifyPatchSpec payload.
   * On PATCH, explicit empty strings for agentId/agentName clear the stored agent sink.
   */
  private buildNotifyPayload(spec: TriggerNotifySpec, forPatch: boolean): Record<string, unknown> {
    const normalized = normalizeNotifySpec(spec);
    const payload: Record<string, unknown> = {
      onOutcomes: [...normalized.onOutcomes],
      userNotice: normalized.userNotice,
    };
    if (forPatch) {
      payload['agentId'] = normalized.agentId;
      payload['agentName'] = normalized.agentName;
    } else {
      if (normalized.agentId) payload['agentId'] = normalized.agentId;
      if (normalized.agentName) payload['agentName'] = normalized.agentName;
    }
    return payload;
  }

  /**
   * Omit untrustedVars on message and dispatch_agent payloads when saving so
   * the hub derives and stores the list from the current templates (ptone/scion#9776).
   */
  private sanitizeActionForSave(action: TriggerActionSpec): TriggerActionSpec {
    if (action.type === 'message' || action.type === 'dispatch_agent') {
      const copy = { ...action };
      delete copy.untrustedVars;
      return copy;
    }
    return action;
  }

  private async submitTriggerForm(): Promise<void> {
    if (!this.projectId) return;
    if (!this.formName.trim()) {
      this.formError = 'Name is required.';
      return;
    }
    const mode = this.sourceIdModeFor(this.formSourceKind);
    const effectiveSourceId = mode === 'none' ? '' : this.formSourceId.trim();
    if (mode === 'endpoint' && !effectiveSourceId) {
      this.formError = 'Source endpoint is required.';
      return;
    }
    if (this.activeAuthoringPane === 'form' && !this.formAuthoringValid) {
      this.formError = this.formAuthoringErrors.join('; ') || 'Fix the form errors before saving.';
      return;
    }

    const matchPayload: Record<string, unknown> = {
      types: this.formTypes,
      rules: this.formRules,
    };
    if (this.formMatchFormDropped) {
      matchPayload['form'] = null;
    } else if (this.formMatchForm !== undefined && this.formMatchForm !== null) {
      matchPayload['form'] = this.formMatchForm;
    }

    const subjectPayload: Record<string, unknown> = {
      mode: this.formSubjectMode || 'new',
    };
    if (this.formSubjectExpr.trim()) {
      subjectPayload['dialect'] = 'cel';
      subjectPayload['expr'] = this.formSubjectExpr.trim();
    }
    if (this.formSubjectMode === 'reuse' && this.formCoalesceWindow.trim()) {
      subjectPayload['coalesce_window'] = this.formCoalesceWindow.trim();
    }

    let body: Record<string, unknown>;
    if (this.editingTrigger) {
      // R1: diff against the loaded trigger so rename/description edits never
      // touch source/match/action/subject or re-attribute recorded authority.
      body = this.buildDiffPatchBody(
        this.editingTrigger,
        effectiveSourceId,
        matchPayload,
        subjectPayload
      );
    } else {
      body = {
        name: this.formName.trim(),
        description: this.formDescription.trim(),
        source: {
          kind: this.formSourceKind,
          id: effectiveSourceId,
        },
        match: matchPayload,
        subject: subjectPayload,
      };

      // P9 HOOK (ptone/scion#9065): when multiActionEnabled is true, send `actions[]`.
      // Until P9 merges on the Hub, send the single `action` object.
      const firstAction = this.formActions[0];
      if (this.multiActionEnabled) {
        body['actions'] = this.formActions
          .filter((a) => !this.isReadOnlyActionType(a.type))
          .map((a) => this.sanitizeActionForSave(a));
      } else if (firstAction && !this.isReadOnlyActionType(firstAction.type)) {
        body['action'] = this.sanitizeActionForSave(firstAction);
      }

      const maxFpm = parseInt(this.formMaxFiresPerMinute, 10);
      if (Number.isFinite(maxFpm) && maxFpm > 0) {
        body['maxFiresPerMinute'] = maxFpm;
      }
      const maxConc = parseInt(this.formMaxConcurrentDispatches, 10);
      if (
        Number.isFinite(maxConc) &&
        maxConc > 0 &&
        this.formActions.some((a) => a.type === 'dispatch_agent')
      ) {
        body['maxConcurrentDispatches'] = maxConc;
      }

      body['notify'] = this.buildNotifyPayload(this.formNotify, false);
    }

    this.saving = true;
    this.formError = null;
    this.saveWarnings = [];
    this.whereRowErrors = {};
    this.subjectError = null;
    try {
      const basePath = `/api/v1/projects/${encodeURIComponent(this.projectId)}/triggers`;
      const res = await apiFetch(
        this.editingTrigger
          ? `${basePath}/${encodeURIComponent(this.editingTrigger.id)}`
          : basePath,
        {
          method: this.editingTrigger ? 'PATCH' : 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(body),
          suppressAccessDeniedToast: true,
        }
      );
      if (!res.ok) {
        const cloned = res.clone();
        try {
          const parsedBody = (await cloned.json()) as unknown;
          const rowErrors = parseTriggerRuleRowErrors(parsedBody);
          if (Object.keys(rowErrors).length > 0) {
            this.whereRowErrors = rowErrors;
          }
          this.subjectError = parseTriggerSubjectError(parsedBody);
        } catch {
          // Non-JSON error body
        }
        this.formError = await extractApiError(res, `HTTP ${res.status}`);
        return;
      }
      let savedBody: unknown = null;
      try {
        savedBody = (await res.json()) as unknown;
      } catch {
        // Empty or non-JSON success body
      }
      this.saveWarnings = extractTriggerWarningMessages(savedBody);
      this.dialogOpen = false;
      this.editingTrigger = null;
      await this.loadTriggers();
    } catch (err) {
      this.formError = err instanceof Error ? err.message : 'Request failed';
    } finally {
      this.saving = false;
    }
  }

  private async togglePauseResume(tr: TriggerDefinition): Promise<void> {
    const action = tr.status === 'active' ? 'pause' : 'resume';
    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/triggers/${encodeURIComponent(tr.id)}/${action}`,
        { method: 'POST' }
      );
      if (!res.ok) {
        this.error = await extractApiError(res, `HTTP ${res.status}`);
        return;
      }
      await this.loadTriggers();
    } catch (err) {
      this.error = err instanceof Error ? err.message : `Failed to ${action} trigger`;
    }
  }

  private async openPreview(tr: TriggerDefinition): Promise<void> {
    this.previewTrigger = tr;
    this.previewDialogOpen = true;
    this.previewLoading = true;
    this.previewError = null;
    this.previewResult = null;
    this.previewEventId = '';

    try {
      const evParams = new URLSearchParams({ limit: '1' });
      if (tr.source.id) {
        evParams.set('sourceId', tr.source.id);
      } else if (tr.source.kind) {
        evParams.set('source', tr.source.kind);
      }
      const evUrl = `/api/v1/projects/${encodeURIComponent(this.projectId)}/trigger-events?${evParams.toString()}`;
      const evRes = await apiFetch(evUrl);
      if (!evRes.ok) {
        this.previewError = await extractApiError(evRes, `HTTP ${evRes.status}`);
        return;
      }
      const evData = (await evRes.json()) as ListTriggerEventsResponse;
      const latest = evData.events?.[0];
      if (!latest) {
        this.previewError = 'No events have been received for this source yet.';
        return;
      }
      this.previewEventId = latest.id;

      const renderUrl = `/api/v1/projects/${encodeURIComponent(this.projectId)}/triggers/${encodeURIComponent(tr.id)}/render?eventId=${encodeURIComponent(latest.id)}`;
      const renderRes = await apiFetch(renderUrl, { method: 'POST' });
      if (!renderRes.ok) {
        this.previewError = await extractApiError(renderRes, `HTTP ${renderRes.status}`);
        return;
      }
      this.previewResult = (await renderRes.json()) as TriggerRenderResponse;
    } catch (err) {
      this.previewError = err instanceof Error ? err.message : 'Preview failed';
    } finally {
      this.previewLoading = false;
    }
  }

  private async confirmDetach(): Promise<void> {
    if (!this.detachTarget || this.detaching) return;
    const target = this.detachTarget.trigger;
    if (target.match.rulesBroken) {
      this.detachError =
        'Cannot detach this rule because its stored match rules are corrupt. Fix or recreate the rule first.';
      return;
    }
    this.detaching = true;
    this.detachError = null;
    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/triggers/${encodeURIComponent(target.id)}`,
        {
          method: 'PATCH',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            match: { form: null },
            expectedRevision: target.revision,
          }),
        }
      );
      if (!res.ok) {
        const apiErr = await extractApiError(res, `HTTP ${res.status}`);
        if (res.status === 409) {
          this.detachTarget = null;
          this.detachError = null;
          await this.loadTriggers();
          if (!this.error) {
            this.error = 'This rule was changed elsewhere; reopen to detach.';
          }
        } else {
          this.detachError = apiErr;
        }
        return;
      }
      this.detachTarget = null;
      await this.loadTriggers();
    } catch (err) {
      this.detachError = err instanceof Error ? err.message : 'Failed to detach form';
    } finally {
      this.detaching = false;
    }
  }

  private async confirmDelete(): Promise<void> {
    if (!this.deleteTarget) return;
    this.deleting = true;
    try {
      const target = this.deleteTarget;
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/triggers/${encodeURIComponent(target.id)}`,
        { method: 'DELETE' }
      );
      if (!res.ok) {
        this.error = await extractApiError(res, `HTTP ${res.status}`);
        return;
      }
      this.deleteTarget = null;
      await this.loadTriggers();
    } catch (err) {
      this.error = err instanceof Error ? err.message : 'Failed to delete trigger';
    } finally {
      this.deleting = false;
    }
  }

  private toggleExpand(id: string): void {
    const next = new Set(this.expandedIds);
    if (next.has(id)) next.delete(id);
    else next.add(id);
    this.expandedIds = next;
  }

  private formatActionSummary(tr: TriggerDefinition): string {
    const actions = getTriggerActions(tr);
    if (actions.length === 0) return '—';
    if (actions.length > 1) {
      return `${actions.length} actions (${actions.map((a) => a.type).join(', ')})`;
    }
    const a = actions[0];
    if (a.type === 'exec') {
      return formatRedactedExecSummary(a);
    }
    if (a.type === 'message') {
      return `message → ${a.agentName || a.agentId || 'agent'}`;
    }
    if (a.type === 'dispatch_agent') {
      return `dispatch → ${a.template || 'template'}`;
    }
    return a.type;
  }

  private formatActionDetailLine(a: TriggerActionSpec): string {
    if (a.type === 'exec') {
      return formatRedactedExecSummary(a);
    }
    if (a.type === 'message') {
      const target = a.agentName || a.agentId || 'agent';
      return a.message ? `message → ${target}: ${a.message}` : `message → ${target}`;
    }
    if (a.type === 'dispatch_agent') {
      const target = a.template || 'template';
      return a.task ? `dispatch_agent → ${target}: ${a.task}` : `dispatch_agent → ${target}`;
    }
    const targetSuffix = a.target ? ` (${a.target})` : '';
    const bodySuffix = a.body ? `: ${a.body}` : '';
    return `${a.type}${targetSuffix}${bodySuffix}`;
  }

  private endpointLabel(source: { kind: string; id: string }): string {
    if (source.kind === 'webhook') {
      const found = this.endpoints.find((ep) => ep.id === source.id);
      if (found) return `webhook: ${found.name}`;
    }
    const reg = getSourceKind(source.kind);
    if (reg?.formatSourceLabel) {
      return reg.formatSourceLabel(source);
    }
    return `${source.kind}: ${source.id}`;
  }

  private formatNotifySummary(notify?: TriggerNotifySpec): string {
    const norm = normalizeNotifySpec(notify);
    const parts: string[] = [];
    parts.push(`User notice: ${norm.userNotice ? 'on' : 'off'}`);
    if (norm.agentName || norm.agentId) {
      parts.push(`Agent: ${norm.agentName || norm.agentId}`);
    }
    parts.push(`On: ${norm.onOutcomes.join(', ')}`);
    return parts.join(' · ');
  }

  private renderSlotPreview(label: string, slot: TriggerRenderSlotResult | undefined) {
    if (!slot) return nothing;
    return html`
      <div class="preview-slot" data-preview-slot=${label}>
        <div class="detail-label">${label}</div>
        <pre>${slot.rendered}</pre>
        ${slot.used && slot.used.length > 0
          ? html`
              <div class="var-badges">
                ${slot.used.map(
                  (u) => html`
                    <sl-badge
                      variant=${u.class === 'untrusted' ? 'warning' : 'neutral'}
                      data-var-class=${u.class}
                    >
                      ${u.path} (${u.class})
                    </sl-badge>
                  `
                )}
              </div>
            `
          : nothing}
      </div>
    `;
  }

  override render() {
    if (this.loading) {
      return html`
        <div class="loading-state">
          <sl-spinner></sl-spinner>
          <p>Loading trigger rules...</p>
        </div>
      `;
    }

    return html`
      <div class="toolbar">
        ${this.canCreateTriggers
          ? html`
              <sl-button
                variant="primary"
                size="small"
                data-create-trigger
                @click=${() => this.openCreateDialog()}
              >
                <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                Create Rule
              </sl-button>
            `
          : html`
              <sl-tooltip content="Read-only: you do not have permission to create triggers">
                <span style="display: inline-flex">
                  <sl-button variant="primary" size="small" data-create-trigger disabled>
                    <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                    Create Rule
                  </sl-button>
                </span>
              </sl-tooltip>
            `}
        <sl-button size="small" variant="default" @click=${() => this.loadTriggers()}>
          <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
          Refresh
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
              data-testid="trigger-save-warnings"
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
      ${this.triggers.length === 0
        ? html`
            <div class="empty-state">
              <sl-icon name="lightning-charge"></sl-icon>
              <h3>No trigger rules</h3>
              <p>Create a rule to match incoming events and message or dispatch agents.</p>
            </div>
          `
        : html`
            <div class="table-container">
              <table>
                <thead>
                  <tr>
                    <th>Rule</th>
                    <th>Action</th>
                    <th>Status</th>
                    <th>Fires</th>
                    <th>Actions</th>
                  </tr>
                </thead>
                <tbody>
                  ${this.triggers.map((tr) => {
                    const expanded = this.expandedIds.has(tr.id);
                    const managed = getManagedRuleLink(tr);
                    return html`
                      <tr data-trigger-row=${tr.id}>
                        <td>
                          <div style="display: flex; align-items: flex-start; gap: 0.375rem;">
                            <sl-icon-button
                              name=${expanded ? 'chevron-down' : 'chevron-right'}
                              label="Toggle rule details"
                              data-expand-trigger=${tr.id}
                              @click=${() => this.toggleExpand(tr.id)}
                            ></sl-icon-button>
                            <div>
                              <div class="rule-name-row">
                                <span class="rule-name">${tr.name}</span>
                                ${managed
                                  ? html`
                                      <sl-badge variant="neutral" data-managed-rule-badge=${tr.id}>
                                        ${managed.badge || 'Managed externally'}
                                      </sl-badge>
                                    `
                                  : nothing}
                              </div>
                              <div class="rule-meta">${this.endpointLabel(tr.source)}</div>
                            </div>
                          </div>
                        </td>
                        <td class="mono" data-trigger-action-summary=${tr.id}>
                          ${this.formatActionSummary(tr)}
                        </td>
                        <td>
                          <sl-badge variant=${tr.status === 'active' ? 'success' : 'warning'}>
                            ${tr.status}
                          </sl-badge>
                          ${tr.statusReason
                            ? html`<div class="rule-meta">${tr.statusReason}</div>`
                            : nothing}
                        </td>
                        <td>
                          <div>${tr.fireCount} fires / ${tr.errorCount} errors</div>
                          ${tr.lastFireAt
                            ? html`
                                <div
                                  class="rule-meta"
                                  title=${formatInstantWithZone(tr.lastFireAt)}
                                >
                                  Last: ${tr.lastFireStatus || '—'}
                                  (${formatRelative(tr.lastFireAt)})
                                </div>
                              `
                            : nothing}
                        </td>
                        <td class="actions-cell">
                          <sl-icon-button
                            name="eye"
                            label="Preview render"
                            data-preview-trigger=${tr.id}
                            @click=${() => this.openPreview(tr)}
                          ></sl-icon-button>
                          ${managed
                            ? html`
                                <a
                                  class="managed-edit-link"
                                  href=${managed.href}
                                  data-managed-rule-link=${tr.id}
                                >
                                  ${managed.label}
                                </a>
                                ${managed.detach
                                  ? html`
                                      <sl-button
                                        size="small"
                                        variant="text"
                                        ?disabled=${Boolean(tr.match.rulesBroken)}
                                        title=${tr.match.rulesBroken
                                          ? 'Cannot detach while stored match rules are corrupt'
                                          : ''}
                                        data-detach-trigger=${tr.id}
                                        @click=${() => {
                                          if (tr.match.rulesBroken || !managed.detach) return;
                                          this.detachError = null;
                                          this.detachTarget = {
                                            trigger: tr,
                                            detach: managed.detach,
                                          };
                                        }}
                                      >
                                        ${managed.detach.label}
                                      </sl-button>
                                    `
                                  : nothing}
                              `
                            : html`
                                <sl-icon-button
                                  name="pencil"
                                  label="Edit rule"
                                  data-edit-trigger=${tr.id}
                                  @click=${() => this.openEditDialog(tr)}
                                ></sl-icon-button>
                              `}
                          <sl-icon-button
                            name=${tr.status === 'active' ? 'pause-circle' : 'play-circle'}
                            label=${tr.status === 'active' ? 'Pause rule' : 'Resume rule'}
                            data-toggle-trigger=${tr.id}
                            @click=${() => this.togglePauseResume(tr)}
                          ></sl-icon-button>
                          <sl-icon-button
                            name="trash"
                            label="Delete rule"
                            data-delete-trigger=${tr.id}
                            @click=${() => {
                              this.deleteTarget = tr;
                            }}
                          ></sl-icon-button>
                        </td>
                      </tr>
                      ${expanded
                        ? html`
                            <tr class="expand-row" data-trigger-detail=${tr.id}>
                              <td colspan="5">
                                <div class="detail-grid">
                                  <div>
                                    <div class="detail-label">Match Types</div>
                                    <div class="mono">
                                      ${(tr.match.types ?? []).join(', ') || '—'}
                                    </div>
                                  </div>
                                  <div>
                                    <div class="detail-label">Where Rules</div>
                                    <div class="mono" data-trigger-detail-rules=${tr.id}>
                                      ${tr.match.rules.length === 0
                                        ? 'Types-only (no where rules)'
                                        : tr.match.rules.map(
                                            (r, i) =>
                                              html`<div>${i + 1}. [${r.dialect}] ${r.expr}</div>`
                                          )}
                                    </div>
                                  </div>
                                  <div data-trigger-detail-actions=${tr.id}>
                                    <div class="detail-label">Actions</div>
                                    <div class="mono">
                                      ${getTriggerActions(tr).length === 0
                                        ? '—'
                                        : getTriggerActions(tr).map(
                                            (a, i) =>
                                              html`<div>
                                                ${i + 1}. ${this.formatActionDetailLine(a)}
                                              </div>`
                                          )}
                                    </div>
                                  </div>
                                  <div>
                                    <div class="detail-label">Subject &amp; Limits</div>
                                    <div class="rule-meta">
                                      Mode: ${tr.subject.mode || 'new'}
                                      ${tr.subject.coalesce_window
                                        ? ` · Coalesce: ${tr.subject.coalesce_window}`
                                        : ''}
                                      ${tr.maxFiresPerMinute
                                        ? ` · Max ${tr.maxFiresPerMinute}/min`
                                        : ''}
                                      ${tr.maxConcurrentDispatches
                                        ? ` · Max ${tr.maxConcurrentDispatches} concurrent`
                                        : ''}
                                    </div>
                                  </div>
                                  <div>
                                    <div class="detail-label">Revision &amp; Last Outcome</div>
                                    <div class="rule-meta">
                                      Rev ${tr.revision}
                                      ${tr.lastFireStatus
                                        ? html` ·
                                            <sl-badge
                                              variant=${fireStatusBadgeVariant(tr.lastFireStatus)}
                                              >${tr.lastFireStatus}</sl-badge
                                            >`
                                        : nothing}
                                      ${tr.lastFireError
                                        ? html`<div>Error: ${tr.lastFireError}</div>`
                                        : nothing}
                                    </div>
                                  </div>
                                  <div>
                                    <div class="detail-label">Notify on Failure</div>
                                    <div class="rule-meta" data-trigger-notify-summary=${tr.id}>
                                      ${this.formatNotifySummary(tr.notify)}
                                    </div>
                                  </div>
                                </div>
                              </td>
                            </tr>
                          `
                        : nothing}
                    `;
                  })}
                </tbody>
              </table>
            </div>
          `}
      ${this.renderFormDialog()} ${this.renderPreviewDialog()} ${this.renderDetachDialog()}
      <scion-trigger-preview-dialog
        .projectId=${this.projectId}
        .sourceKind=${this.testRuleTarget?.source.kind ?? 'webhook'}
        .sourceId=${this.testRuleTarget?.source.id ?? ''}
        .triggerIds=${this.testRuleTarget ? [this.testRuleTarget.id] : []}
        .triggerName=${this.testRuleTarget?.name ?? ''}
        ?unsavedChanges=${Boolean(this.testRuleTarget)}
        ?open=${Boolean(this.testRuleTarget)}
        @preview-closed=${() => {
          this.testRuleTarget = null;
        }}
      ></scion-trigger-preview-dialog>
      ${this.renderDeleteDialog()}
    `;
  }

  private renderFormDialog() {
    const isEdit = Boolean(this.editingTrigger);
    const formExt = getFormAuthoring(this.formSourceKind);
    const createRedirectUrl =
      !isEdit && !this.createRedirectBypassed
        ? getCreateRedirectUrl(this.formSourceKind, this.projectId, this.formPresetId || undefined)
        : null;
    const sourceKindLabel = getSourceKind(this.formSourceKind)?.label || this.formSourceKind;
    const formPaneContent =
      !createRedirectUrl && formExt && this.activeAuthoringPane === 'form'
        ? renderFormAuthoring(this.formSourceKind, formExt, {
            projectId: this.projectId,
            sourceId: this.formSourceId,
            ...(this.formPresetId ? { presetId: this.formPresetId } : {}),
            initialForm: this.formMatchForm,
            initialTypes: this.formTypes,
            initialRules: this.formRules,
            onChange: (out) => this.handleFormAuthoringOutput(out),
          })
        : null;
    const effectiveAuthoringPane: 'form' | 'cel' =
      formExt && this.activeAuthoringPane === 'form' && formPaneContent !== null ? 'form' : 'cel';

    return html`
      <sl-dialog
        label=${isEdit ? `Edit Rule: ${this.editingTrigger?.name}` : 'Create Trigger Rule'}
        style="--width: 44rem;"
        ?open=${this.dialogOpen}
        data-trigger-dialog
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.dialogOpen = false;
          this.editingTrigger = null;
        }}
      >
        <div class="dialog-form">
          ${this.formError
            ? html`
                <sl-alert variant="danger" open data-trigger-form-error>
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.formError}
                </sl-alert>
              `
            : nothing}
          ${createRedirectUrl
            ? nothing
            : html`
                <div class="field-grid">
                  <sl-input
                    label="Rule name"
                    required
                    placeholder="notify-on-deploy"
                    .value=${this.formName}
                    data-trigger-name-input
                    @sl-input=${(e: Event) => {
                      this.formName = (e.target as HTMLInputElement).value;
                    }}
                  ></sl-input>
                  <sl-input
                    label="Description"
                    placeholder="Optional description"
                    .value=${this.formDescription}
                    data-trigger-description-input
                    @sl-input=${(e: Event) => {
                      this.formDescription = (e.target as HTMLInputElement).value;
                    }}
                  ></sl-input>
                </div>
              `}

          <div class="field-grid">
            <sl-select
              label="Source kind"
              size="small"
              hoist
              .value=${this.formSourceKind}
              data-trigger-source-kind
              @sl-change=${(e: Event) => {
                this.handleSourceKindChange((e.target as HTMLSelectElement).value);
              }}
            >
              <sl-option value="webhook">Webhook endpoint</sl-option>
              ${getRegisteredSourceKinds().map(
                ({ sourceKind, entry }) =>
                  html`<sl-option value=${sourceKind}>${entry.label}</sl-option>`
              )}
              ${this.formSourceKind !== 'webhook' && !getSourceKind(this.formSourceKind)
                ? html`<sl-option value=${this.formSourceKind}>${this.formSourceKind}</sl-option>`
                : nothing}
            </sl-select>
            ${createRedirectUrl || this.sourceIdModeFor(this.formSourceKind) === 'none'
              ? nothing
              : this.sourceIdModeFor(this.formSourceKind) === 'endpoint' &&
                  this.endpoints.length > 0
                ? html`
                    <sl-select
                      label="Webhook endpoint"
                      size="small"
                      hoist
                      .value=${this.formSourceId}
                      data-trigger-source-id
                      @sl-change=${(e: Event) => {
                        this.formSourceId = (e.target as HTMLSelectElement).value;
                      }}
                    >
                      ${this.endpoints.map(
                        (ep) => html`<sl-option value=${ep.id}>${ep.name}</sl-option>`
                      )}
                    </sl-select>
                  `
                : html`
                    <sl-input
                      label=${this.sourceIdModeFor(this.formSourceKind) === 'endpoint'
                        ? 'Webhook endpoint ID'
                        : 'Source ID'}
                      size="small"
                      placeholder="endpoint or source ID"
                      .value=${this.formSourceId}
                      data-trigger-source-id
                      @sl-input=${(e: Event) => {
                        this.formSourceId = (e.target as HTMLInputElement).value;
                      }}
                    ></sl-input>
                  `}
          </div>

          ${createRedirectUrl
            ? html`
                <div class="create-redirect-notice" data-create-redirect-notice>
                  <p class="create-redirect-text">
                    ${sourceKindLabel} automations are configured on the ${sourceKindLabel} page.
                  </p>
                  <div class="create-redirect-actions">
                    <a
                      class="create-redirect-link"
                      href=${createRedirectUrl}
                      data-create-redirect-link
                      @click=${() => {
                        this.dialogOpen = false;
                      }}
                    >
                      Open ${sourceKindLabel} page
                      <sl-icon name="arrow-right"></sl-icon>
                    </a>
                    <sl-button
                      size="small"
                      variant="default"
                      data-create-redirect-cel-escape
                      @click=${() => {
                        this.createRedirectBypassed = true;
                      }}
                    >
                      Write a CEL rule instead
                    </sl-button>
                  </div>
                </div>
              `
            : html`
                ${formExt
                  ? html`
                      <sl-radio-group
                        label="Authoring mode"
                        size="small"
                        .value=${effectiveAuthoringPane}
                        data-authoring-mode
                        @sl-change=${(e: Event) => {
                          const group = e.target as HTMLInputElement;
                          const next = group.value === 'form' ? 'form' : 'cel';
                          if (next === 'form' && this.hasNonCelRules) {
                            this.formAuthoringPane = 'cel';
                            group.value = 'cel';
                            return;
                          }
                          this.formAuthoringPane = next;
                        }}
                      >
                        <sl-radio-button value="form" ?disabled=${this.hasNonCelRules}
                          >${formExt.label || 'Form'}</sl-radio-button
                        >
                        <sl-radio-button value="cel">Advanced (CEL)</sl-radio-button>
                      </sl-radio-group>
                      ${this.hasNonCelRules
                        ? html`
                            <sl-alert variant="neutral" open data-form-pane-disabled-notice>
                              Form mode is disabled because this rule contains elements the form
                              cannot represent. Edit CEL rules below, or use the CLI or API to edit
                              other dialects.
                            </sl-alert>
                          `
                        : nothing}
                    `
                  : nothing}
                ${effectiveAuthoringPane === 'form'
                  ? html` <div data-form-authoring-pane>${formPaneContent}</div> `
                  : html`
                      <div>
                        <div class="detail-label">Event Types</div>
                        <div class="chips-row" style="margin-bottom: 0.5rem;">
                          ${this.formTypes.map(
                            (t) => html`
                              <sl-tag
                                size="small"
                                removable
                                @sl-remove=${() => this.removeTypeChip(t)}
                              >
                                ${t}
                              </sl-tag>
                            `
                          )}
                        </div>
                        <div class="chip-input-row">
                          <sl-input
                            size="small"
                            placeholder="Add event type (e.g. webhook.received)"
                            .value=${this.formTypeDraft}
                            @sl-input=${(e: Event) => {
                              this.formTypeDraft = (e.target as HTMLInputElement).value;
                            }}
                            @keydown=${(e: KeyboardEvent) => {
                              if (e.key === 'Enter') {
                                e.preventDefault();
                                this.addTypeChip();
                              }
                            }}
                          ></sl-input>
                          <sl-button
                            size="small"
                            variant="default"
                            @click=${() => this.addTypeChip()}
                          >
                            Add type
                          </sl-button>
                        </div>
                      </div>

                      <scion-trigger-where-editor
                        .projectId=${this.projectId}
                        .rules=${this.formRules}
                        .admittedDialects=${this.admittedDialects}
                        .rowErrors=${this.whereRowErrors}
                        @rules-changed=${(e: CustomEvent<{ rules: TriggerMatchRuleSpec[] }>) => {
                          this.handleWhereRulesChanged(e.detail.rules);
                        }}
                      ></scion-trigger-where-editor>

                      ${this.renderFieldPalette(getSourceKind(this.formSourceKind)?.fieldPalette)}
                    `}

                <div class="section-divider">${this.multiActionEnabled ? 'Actions' : 'Action'}</div>
                ${this.hasReadOnlyActions
                  ? html`
                      <sl-alert variant="neutral" open data-readonly-actions-notice>
                        This rule includes read-only action types; these actions can only be edited
                        with the CLI or API. Other rule fields can still be updated here.
                      </sl-alert>
                    `
                  : nothing}
                <scion-trigger-action-editor
                  .actions=${this.formActions}
                  .agents=${this.agents}
                  .subjectMode=${this.formSubjectMode}
                  .sourceKind=${this.formSourceKind}
                  .multiActionEnabled=${this.multiActionEnabled}
                  .readonly=${this.hasReadOnlyActions}
                  @actions-changed=${(e: CustomEvent<{ actions: TriggerActionSpec[] }>) => {
                    this.formActions = e.detail.actions;
                  }}
                ></scion-trigger-action-editor>

                <div class="section-divider">Subject &amp; Limits</div>
                <div class="field-grid">
                  <sl-select
                    label="Subject mode"
                    size="small"
                    hoist
                    .value=${this.formSubjectMode}
                    @sl-change=${(e: Event) => {
                      this.formSubjectMode = (e.target as HTMLSelectElement).value;
                    }}
                  >
                    <sl-option value="new">New (always fire)</sl-option>
                    <sl-option value="skip">Skip if subject active</sl-option>
                    <sl-option value="reuse">Reuse live agent</sl-option>
                  </sl-select>
                  <div>
                    <sl-input
                      label="Subject CEL expression (optional)"
                      size="small"
                      placeholder="event.subject"
                      .value=${this.formSubjectExpr}
                      data-subject-expr
                      @sl-input=${(e: Event) => {
                        this.formSubjectExpr = (e.target as HTMLInputElement).value;
                        this.subjectError = null;
                      }}
                    ></sl-input>
                    ${this.subjectError
                      ? html`
                          <div class="inline-rule-error" role="alert" data-subject-error>
                            ${this.subjectError.line !== undefined
                              ? html`<span class="inline-rule-error-pos"
                                  >${this.subjectError.line}${this.subjectError.column !== undefined
                                    ? `:${this.subjectError.column}`
                                    : ''}</span
                                >`
                              : nothing}
                            <span
                              >${this.subjectError.category
                                ? `[${this.subjectError.category}] `
                                : ''}${this.subjectError.message}</span
                            >
                          </div>
                        `
                      : nothing}
                  </div>
                </div>

                ${this.formSubjectMode === 'reuse'
                  ? html`
                      <sl-input
                        label="Coalesce window (optional)"
                        size="small"
                        placeholder="30s"
                        help-text="Duration up to 10m (e.g. 30s, 2m)"
                        .value=${this.formCoalesceWindow}
                        @sl-input=${(e: Event) => {
                          this.formCoalesceWindow = (e.target as HTMLInputElement).value;
                        }}
                      ></sl-input>
                    `
                  : nothing}

                <div class="field-grid">
                  <sl-input
                    label="Max fires per minute (optional)"
                    type="number"
                    size="small"
                    min="0"
                    max="600"
                    .value=${this.formMaxFiresPerMinute}
                    data-trigger-max-fpm
                    @sl-input=${(e: Event) => {
                      this.formMaxFiresPerMinute = (e.target as HTMLInputElement).value;
                    }}
                  ></sl-input>
                  <sl-input
                    label="Max concurrent dispatches (optional)"
                    type="number"
                    size="small"
                    min="0"
                    max="50"
                    .value=${this.formMaxConcurrentDispatches}
                    data-trigger-max-concurrent
                    @sl-input=${(e: Event) => {
                      this.formMaxConcurrentDispatches = (e.target as HTMLInputElement).value;
                    }}
                  ></sl-input>
                </div>

                <div class="section-divider">Notify on Failure</div>
                <scion-trigger-notify-editor
                  .notify=${this.formNotify}
                  .agents=${this.agents}
                  @notify-changed=${(e: CustomEvent<{ notify: TriggerNotifySpec }>) => {
                    this.formNotify = e.detail.notify;
                  }}
                ></scion-trigger-notify-editor>
                ${effectiveAuthoringPane === 'form' &&
                !this.formAuthoringValid &&
                this.formAuthoringErrors.length > 0
                  ? html`
                      <sl-alert variant="warning" open data-form-authoring-errors>
                        <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                        ${this.formAuthoringErrors.map((msg) => html`<div>${msg}</div>`)}
                      </sl-alert>
                    `
                  : nothing}
              `}
        </div>

        <sl-button
          slot="footer"
          variant="default"
          @click=${() => {
            this.dialogOpen = false;
          }}
          >Cancel</sl-button
        >
        ${isEdit && this.editingTrigger?.source.kind === 'webhook' && this.editingTrigger.source.id
          ? html`
              <sl-button
                slot="footer"
                variant="default"
                data-test-rule
                @click=${() => {
                  this.testRuleTarget = this.editingTrigger;
                }}
              >
                <sl-icon slot="prefix" name="lightning-charge"></sl-icon>
                Test rule
              </sl-button>
            `
          : nothing}
        ${createRedirectUrl
          ? nothing
          : html`
              <sl-button
                slot="footer"
                variant="primary"
                ?loading=${this.saving}
                ?disabled=${this.saving ||
                (effectiveAuthoringPane === 'form' && !this.formAuthoringValid)}
                data-submit-trigger
                @click=${() => this.submitTriggerForm()}
              >
                ${isEdit ? 'Save Rule' : 'Create Rule'}
              </sl-button>
            `}
      </sl-dialog>
    `;
  }

  private renderPreviewDialog() {
    const res = this.previewResult;
    return html`
      <sl-dialog
        label=${`Template Preview: ${this.previewTrigger?.name ?? ''}`}
        style="--width: 44rem;"
        ?open=${this.previewDialogOpen}
        data-preview-dialog
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.previewDialogOpen = false;
          this.previewTrigger = null;
          this.previewResult = null;
        }}
      >
        ${this.previewLoading
          ? html`
              <div class="loading-state">
                <sl-spinner></sl-spinner>
                <p>Rendering against latest event...</p>
              </div>
            `
          : this.previewError
            ? html`
                <sl-alert variant="danger" open>
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  ${this.previewError}
                </sl-alert>
              `
            : res
              ? html`
                  <div class="rule-meta" style="margin-bottom: 0.75rem;">
                    Rendered against event <span class="mono">${this.previewEventId}</span>
                  </div>
                  ${res.notes?.map(
                    (n) => html`
                      <sl-alert variant="neutral" open style="margin-bottom: 0.75rem;">
                        ${n}
                      </sl-alert>
                    `
                  )}
                  ${res.errors && res.errors.length > 0
                    ? html`
                        <sl-alert variant="danger" open style="margin-bottom: 0.75rem;">
                          <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                          ${res.errors.map(
                            (err) =>
                              html`<div>
                                <strong>${err.slot}</strong> (${err.kind}):
                                ${err.message || err.path || 'Render error'}
                              </div>`
                          )}
                        </sl-alert>
                      `
                    : nothing}
                  ${this.renderSlotPreview('message', res.slots.message)}
                  ${this.renderSlotPreview('task', res.slots.task)}
                  ${this.renderSlotPreview('name', res.slots.name)}
                  ${this.renderSlotPreview('branch', res.slots.branch)}
                  ${this.renderSlotPreview('reuseMessage', res.slots.reuseMessage)}
                  ${this.renderSlotPreview('body', res.slots.body)}
                  ${res.slots.labels
                    ? Object.entries(res.slots.labels).map(([k, v]) =>
                        this.renderSlotPreview(`label:${k}`, v)
                      )
                    : nothing}
                `
              : nothing}

        <sl-button
          slot="footer"
          variant="primary"
          @click=${() => {
            this.previewDialogOpen = false;
          }}
        >
          Close
        </sl-button>
      </sl-dialog>
    `;
  }

  private renderDetachDialog() {
    const target = this.detachTarget;
    return html`
      <sl-dialog
        label=${target?.detach.label || 'Detach form'}
        ?open=${Boolean(target)}
        data-detach-trigger-dialog
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.detachTarget = null;
          this.detachError = null;
        }}
      >
        <p data-detach-confirm-text>${target?.detach.confirmText}</p>
        ${this.detachError
          ? html`
              <sl-alert variant="danger" open data-detach-error>
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${this.detachError}
              </sl-alert>
            `
          : nothing}
        <sl-button
          slot="footer"
          variant="default"
          data-cancel-detach-trigger
          @click=${() => {
            this.detachTarget = null;
            this.detachError = null;
          }}
        >
          Cancel
        </sl-button>
        <sl-button
          slot="footer"
          variant="warning"
          ?loading=${this.detaching}
          data-confirm-detach-trigger
          @click=${() => void this.confirmDetach()}
        >
          ${target?.detach.label || 'Detach form'}
        </sl-button>
      </sl-dialog>
    `;
  }

  private renderDeleteDialog() {
    return html`
      <sl-dialog
        label="Delete Trigger Rule"
        ?open=${Boolean(this.deleteTarget)}
        @sl-after-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.deleteTarget = null;
        }}
      >
        <p>Delete rule <strong>${this.deleteTarget?.name}</strong>? This cannot be undone.</p>
        <sl-button
          slot="footer"
          variant="default"
          @click=${() => {
            this.deleteTarget = null;
          }}
          >Cancel</sl-button
        >
        <sl-button
          slot="footer"
          variant="danger"
          ?loading=${this.deleting}
          data-confirm-delete-trigger
          @click=${() => this.confirmDelete()}
        >
          Delete Rule
        </sl-button>
      </sl-dialog>
    `;
  }
}

/**
 * Parses a Go-style duration string (e.g. "5m", "5m0s", "300s", "1h30m", "500ms")
 * into milliseconds for canonical equality comparison, or returns null if unparseable.
 */
export function parseDurationMs(raw: string | undefined): number | null {
  if (!raw) return null;
  const trimmed = raw.trim();
  if (!trimmed) return null;
  if (trimmed === '0') return 0;
  const unitMs: Record<string, number> = {
    ms: 1,
    s: 1000,
    m: 60_000,
    h: 3_600_000,
  };
  let total = 0;
  let pos = 0;
  const re = /(\d+(?:\.\d+)?)(ms|s|m|h)/g;
  let match: RegExpExecArray | null;
  while ((match = re.exec(trimmed)) !== null) {
    if (match.index !== pos) return null;
    const num = Number(match[1]);
    const mult = unitMs[match[2]];
    if (!Number.isFinite(num) || mult === undefined) return null;
    total += num * mult;
    pos = re.lastIndex;
  }
  return pos === trimmed.length && pos > 0 ? total : null;
}

function durationsEqual(a: string, b: string): boolean {
  const ta = a.trim();
  const tb = b.trim();
  if (ta === tb) return true;
  if (!ta || !tb) return false;
  const pa = parseDurationMs(ta);
  const pb = parseDurationMs(tb);
  if (pa !== null && pb !== null) return pa === pb;
  return false;
}

function canonicalizeValue(value: unknown, opts: { stripFalsyDefaults?: boolean } = {}): unknown {
  if (value === null || value === undefined || typeof value !== 'object') {
    return value;
  }
  if (Array.isArray(value)) {
    return value.map((item) => canonicalizeValue(item, opts));
  }
  const obj = value as Record<string, unknown>;
  const sorted: Record<string, unknown> = {};
  for (const key of Object.keys(obj).sort()) {
    const rawVal = obj[key];
    if (rawVal === undefined) continue;
    const val = canonicalizeValue(rawVal, opts);
    if (opts.stripFalsyDefaults) {
      if (val === '' || val === false) continue;
      if (Array.isArray(val) && val.length === 0) continue;
      if (
        val !== null &&
        typeof val === 'object' &&
        !Array.isArray(val) &&
        Object.keys(val).length === 0
      ) {
        continue;
      }
    }
    sorted[key] = val;
  }
  return sorted;
}

/**
 * Key-order-independent deep equality for R1 edit diffing (O-A).
 * Always normalises `undefined`/absent object properties; when
 * `stripFalsyDefaults` is set (for Go `omitempty` action structs), also
 * normalises empty strings, `false`, empty arrays, and empty objects.
 */
export function canonicalDeepEqual(
  a: unknown,
  b: unknown,
  opts: { stripFalsyDefaults?: boolean } = {}
): boolean {
  return JSON.stringify(canonicalizeValue(a, opts)) === JSON.stringify(canonicalizeValue(b, opts));
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-trigger-list': ScionTriggerList;
  }
}
