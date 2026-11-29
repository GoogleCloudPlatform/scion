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
 * Ordered `where` match-rules list editor for Triggers (Stage 2 §9.1,
 * mixed-rule-arrays §2–§4, J16-0 host prep).
 *
 * Thin Triggers consumer of the shared `scion-step-list-editor` base
 * (`web/src/components/shared/step-list-editor.ts`): supplies a per-dialect
 * row renderer map (body plus Base A's badge, detail, and help slots) and
 * DIAL-driven dialect options (showing non-admitted dialects as disabled with
 * closed reason labels).
 *
 * Until J16-1 (`web/src/components/shared/system-one/`) and J16-2 land,
 * `system_one` uses a read-only J16c-style stub renderer that never mutates
 * or re-serialises the rule. J16-2 can drop in `<scion-system-one-spec-editor>`
 * and `<scion-system-one-instance-picker>` via `dialectRenderers` (or by
 * replacing `SYSTEM_ONE_STUB_RENDERER`) without changing the host.
 *
 * Exported so source form-authoring panes can render compiled rules read-only.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property } from 'lit/decorators.js';
import {
  StepListEditorController,
  renderStepListEditor,
  stepListEditorStyles,
  type StepBodyRenderContext,
  type StepDialectAdmission,
  type StepDialectRenderers,
  type StepListAttrNames,
  type StepRowSlotRenderers,
} from '../shared/step-list-editor.js';
import {
  FALLBACK_TRIGGER_DIALECTS,
  formatTriggerDialectReason,
  lookupTriggerDialectLabel,
  type TriggerDialectCapability,
  type TriggerMatchRuleSpec,
  type TriggerRuleRowError,
} from './types.js';

/** Reachability and cost hint rendered in the help slot for `system_one` rows (J16 §2). */
export const SYSTEM_ONE_REACHABILITY_HINT =
  'Runs only when every earlier row passes; a model call per matching event; not evaluated in dry runs.';

/** Closed host label shown when a dialect is server-admitted but its renderer is still a read-only stub. */
const STUB_EDITOR_UNAVAILABLE_REASON = 'editor not yet available';

/** Closed host badge labels (UI-SH rev 3 I1: never echo raw untrusted tokens). */
const TRIGGER_DIALECT_BADGE_LABELS: Record<string, string> = {
  system_one: 'System One',
};

function formatDialectBadgeLabel(dialect: string): string | undefined {
  return Object.prototype.hasOwnProperty.call(TRIGGER_DIALECT_BADGE_LABELS, dialect)
    ? TRIGGER_DIALECT_BADGE_LABELS[dialect]
    : undefined;
}

/** Context passed to each per-dialect row renderer in `scion-trigger-where-editor`. */
export interface WhereDialectRenderContext extends StepBodyRenderContext<TriggerMatchRuleSpec> {
  /** Project ID for project-scoped row controls (e.g. `<scion-system-one-instance-picker>`). */
  projectId: string;
  /** Per-row compile/validation error from the hub (already cleared on structural edits). */
  error?: TriggerRuleRowError | undefined;
}

/**
 * Per-dialect row renderer seam wired to Base A's body and three per-row slots
 * (`row-badge-{i}`, `row-detail-{i}`, `row-help-{i}`).
 */
export interface WhereDialectRowRenderer {
  /**
   * When true, rows of this dialect are read-only at the host level: existing
   * rows render a locked display-only dialect pill (no select) and no row may
   * switch into or be created with this dialect until a non-readonly renderer
   * is supplied (e.g. J16-2 via `dialectRenderers`).
   */
  readonly?: boolean;
  badge?: (ctx: WhereDialectRenderContext) => TemplateResult | typeof nothing;
  body?: (ctx: WhereDialectRenderContext) => TemplateResult | typeof nothing;
  detail?: (ctx: WhereDialectRenderContext) => TemplateResult | typeof nothing;
  help?: (ctx: WhereDialectRenderContext) => TemplateResult | typeof nothing;
}

/** Map of dialect name (plus `'*'` fallback) -> row renderer. */
export type WhereDialectRendererMap = Record<string, WhereDialectRowRenderer>;

const WHERE_LIST_ATTRS: StepListAttrNames = {
  addButton: 'data-add-where-rule',
  empty: 'data-where-empty',
  row: 'data-where-row',
  nonAdmitted: 'data-where-non-admitted',
  dialect: 'data-where-dialect',
  dialectReadonly: 'data-where-dialect-readonly',
  moveUp: 'data-where-up',
  moveDown: 'data-where-down',
  remove: 'data-where-remove',
  error: 'data-where-error',
};

const WHERE_LIST_COPY = {
  heading: 'Match rules (where)',
  hint: 'Evaluated in order (AND with short-circuit). Leave empty for a Types-only rule.',
  emptyText: 'No match rules — matches all selected event types (Types-only rule).',
  addLabel: 'Add rule',
  moveUpLabel: 'Move rule up',
  moveDownLabel: 'Move rule down',
  removeLabel: 'Remove rule',
};

function renderWhereRuleBody(ctx: WhereDialectRenderContext) {
  const { step, index, readonly, nonAdmitted, admission, onChange } = ctx;
  return html`
    <sl-textarea
      class="expr-input"
      size="small"
      rows="2"
      resize="auto"
      placeholder="event.attributes.env == 'prod'"
      help-text=${nonAdmitted
        ? admission?.reason
          ? `This rule uses ${step.dialect} (${admission.reason}); edit it with the CLI or API.`
          : `This rule uses ${step.dialect}; edit it with the CLI or API.`
        : nothing}
      ?readonly=${readonly}
      .value=${step.expr}
      data-where-expr=${index}
      @sl-input=${(e: Event) => {
        if (readonly) return;
        const ta = e.target as HTMLTextAreaElement;
        onChange({ ...step, expr: ta.value });
      }}
    ></sl-textarea>
  `;
}

/**
 * J16-0 read-only stub renderer for `system_one` rows.
 *
 * Uses Base A's three per-row slots:
 * - `badge`: host-rendered dialect badge from the closed label map (I1).
 * - `detail`: read-only J16c-style opaque summary; never editable, never
 *   mutates or re-serialises `step.expr`.
 * - `help`: reachability/cost hint (and the slot where J16-2 mounts
 *   `<scion-system-one-instance-picker>`).
 *
 * TODO(J16-2): Replace this stub with the J16-1 components exported from
 * `web/src/components/shared/system-one/` (barrel `index.ts`):
 * - `detail`: `<scion-system-one-spec-editor>` (structured spec editor) with
 *   `.value=${step.expr}`, `.errors=${error}`, `.readonly=${readonly}`,
 *   `.maxBytes=${4096}`, `.placeholder=...`, `@value-changed`.
 * - `help`: `<scion-system-one-instance-picker>` with `.projectId=${projectId}`,
 *   `.value=<picked instance ref from spec per design §2>`, `.readonly=${readonly}`,
 *   `@value-changed`, `@instances-loaded` (wire host state/re-render for the
 *   reachability hint and suppress duplicate Base A `row-error` display).
 */
export const SYSTEM_ONE_STUB_RENDERER: WhereDialectRowRenderer = {
  readonly: true,
  badge: ({ step, index }) => {
    const label = formatDialectBadgeLabel(step.dialect);
    if (!label) return nothing;
    return html`
      <span class="dialect-badge" data-where-dialect-badge=${index} data-dialect=${step.dialect}
        >${label}</span
      >
    `;
  },
  body: () => nothing,
  detail: ({ step, index, nonAdmitted, admission }) => html`
    <div class="system-one-stub" data-system-one-stub=${index}>
      <sl-textarea
        class="expr-input"
        size="small"
        rows="2"
        resize="auto"
        readonly
        help-text=${nonAdmitted
          ? admission?.reason
            ? `This rule uses ${step.dialect} (${admission.reason}); edit it with the CLI or API.`
            : `This rule uses ${step.dialect}; edit it with the CLI or API.`
          : 'This System One rule is read-only until the System One editor is enabled; edit it with the CLI or API.'}
        .value=${step.expr}
        data-where-expr=${index}
      ></sl-textarea>
    </div>
  `,
  help: ({ index }) => html`
    <div class="system-one-hint" data-where-system-one-hint=${index}>
      ${SYSTEM_ONE_REACHABILITY_HINT}
    </div>
  `,
};

export const DEFAULT_WHERE_DIALECT_RENDERERS: WhereDialectRendererMap = {
  cel: { body: renderWhereRuleBody },
  system_one: SYSTEM_ONE_STUB_RENDERER,
  '*': { body: renderWhereRuleBody },
};

@customElement('scion-trigger-where-editor')
export class ScionTriggerWhereEditor extends LitElement {
  /** Project ID passed through to project-scoped dialect renderers (e.g. instance picker). */
  @property({ type: String })
  projectId = '';

  @property({ type: Array })
  rules: TriggerMatchRuleSpec[] = [];

  @property({ type: Array })
  admittedDialects: readonly TriggerDialectCapability[] = FALLBACK_TRIGGER_DIALECTS;

  /** Per-row (0-based) compile errors parsed from 400 invalid_rule responses. */
  @property({ type: Object })
  rowErrors: Record<number, TriggerRuleRowError> = {};

  @property({ type: Boolean })
  readonly = false;

  /**
   * Optional per-dialect row renderer overrides merged over
   * `DEFAULT_WHERE_DIALECT_RENDERERS`. Lets J16-2 swap in the System One
   * spec-editor and instance-picker components without changing this host.
   */
  @property({ attribute: false })
  dialectRenderers?: Partial<WhereDialectRendererMap>;

  private readonly ctrl = new StepListEditorController<TriggerMatchRuleSpec>(this);

  static override styles = [
    stepListEditorStyles,
    css`
      .expr-input {
        width: 100%;
      }

      .expr-input::part(textarea) {
        font-family: var(--scion-font-mono);
        font-size: 0.8125rem;
      }

      .dialect-badge {
        display: inline-flex;
        align-items: center;
        padding: 0.125rem 0.5rem;
        font-size: 0.75rem;
        font-weight: 600;
        color: var(--scion-text);
        background: var(--scion-surface);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius-sm);
        flex-shrink: 0;
      }

      .system-one-stub {
        width: 100%;
      }

      .system-one-hint {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }
    `,
  ];

  private emitRules(next: TriggerMatchRuleSpec[]): void {
    this.rules = next;
    this.dispatchEvent(
      new CustomEvent<{ rules: TriggerMatchRuleSpec[] }>('rules-changed', {
        detail: { rules: next },
        bubbles: true,
        composed: true,
      })
    );
  }

  private toStepAdmissions(): StepDialectAdmission[] {
    const out: StepDialectAdmission[] = [];
    for (const d of this.admittedDialects) {
      // Closed dialect label map (UI-SH rev 3.1 I1): unknown dialect names are
      // never offered as raw option text; existing rows of unknown dialects
      // still render read-only via Base A's non-admitted path.
      const label = lookupTriggerDialectLabel(d.dialect);
      if (!label) continue;

      const isReadonlyRenderer = Boolean(this.getRowRenderer(d.dialect)?.readonly);
      const effectiveAdmitted = d.admitted && !isReadonlyRenderer;
      const reasonLabel = d.admitted
        ? isReadonlyRenderer
          ? STUB_EDITOR_UNAVAILABLE_REASON
          : undefined
        : formatTriggerDialectReason(d.reason);

      out.push({
        dialect: d.dialect,
        admitted: effectiveAdmitted,
        ...(reasonLabel !== undefined ? { reason: reasonLabel } : {}),
        label,
      });
    }
    return out;
  }

  private toWhereContext(
    ctx: StepBodyRenderContext<TriggerMatchRuleSpec>
  ): WhereDialectRenderContext {
    return {
      ...ctx,
      projectId: this.projectId,
    };
  }

  private getRowRenderer(dialect: string): WhereDialectRowRenderer | undefined {
    const custom = this.dialectRenderers;
    if (custom && Object.prototype.hasOwnProperty.call(custom, dialect) && custom[dialect]) {
      return custom[dialect];
    }
    if (Object.prototype.hasOwnProperty.call(DEFAULT_WHERE_DIALECT_RENDERERS, dialect)) {
      return DEFAULT_WHERE_DIALECT_RENDERERS[dialect];
    }
    if (custom && Object.prototype.hasOwnProperty.call(custom, '*') && custom['*']) {
      return custom['*'];
    }
    return DEFAULT_WHERE_DIALECT_RENDERERS['*'];
  }

  private buildBaseRenderers(): StepDialectRenderers<TriggerMatchRuleSpec> {
    return {
      '*': (ctx) => {
        const entry = this.getRowRenderer(ctx.step.dialect);
        if (!entry?.body) return nothing;
        return entry.body(this.toWhereContext(ctx));
      },
    };
  }

  private buildBaseRowSlots(): StepRowSlotRenderers<TriggerMatchRuleSpec> {
    return {
      badge: (ctx) => {
        const entry = this.getRowRenderer(ctx.step.dialect);
        return entry?.badge ? entry.badge(this.toWhereContext(ctx)) : nothing;
      },
      detail: (ctx) => {
        const entry = this.getRowRenderer(ctx.step.dialect);
        return entry?.detail ? entry.detail(this.toWhereContext(ctx)) : nothing;
      },
      help: (ctx) => {
        const entry = this.getRowRenderer(ctx.step.dialect);
        return entry?.help ? entry.help(this.toWhereContext(ctx)) : nothing;
      },
    };
  }

  override render() {
    return renderStepListEditor<TriggerMatchRuleSpec>({
      controller: this.ctrl,
      steps: this.rules,
      admittedDialects: this.toStepAdmissions(),
      rowErrors: this.rowErrors,
      readonly: this.readonly,
      showDisabledDialects: true,
      renderers: this.buildBaseRenderers(),
      rowSlots: this.buildBaseRowSlots(),
      createStep: (dialect) => ({ dialect, expr: '' }),
      copy: WHERE_LIST_COPY,
      attrs: WHERE_LIST_ATTRS,
      onStepsChanged: (next) => this.emitRules(next),
      onStepSelect: (index) => {
        this.dispatchEvent(
          new CustomEvent<{ index: number }>('step-select', {
            detail: { index },
            bubbles: true,
            composed: true,
          })
        );
      },
    });
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-trigger-where-editor': ScionTriggerWhereEditor;
  }
}
