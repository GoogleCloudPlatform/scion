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
 * mixed-rule-arrays §2–§4, J16-0 host prep, J16-2 System One integration).
 *
 * Thin Triggers consumer of the shared `scion-step-list-editor` base
 * (`web/src/components/shared/step-list-editor.ts`): supplies a per-dialect
 * row renderer map (body plus Base A's badge, detail, and help slots) and
 * DIAL-driven dialect options (showing non-admitted dialects as disabled with
 * closed reason labels).
 *
 * For `system_one` rows, mounts the shared System One components from
 * `web/src/components/shared/system-one/` (`<scion-system-one-spec-editor>` in
 * Base A's `detail` slot and `<scion-system-one-instance-picker>` in `help`),
 * suppresses duplicate Base A row-error display, and keeps `instances-loaded`
 * state in the host so the reachability/instance hint updates without adding
 * state to the pure renderer.
 *
 * Exported so source form-authoring panes can render compiled rules read-only.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { apiFetch } from '../../client/api.js';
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
import { autoResizeTextareaStyles } from '../shared/styles.js';
import '../shared/system-one/index.js';
import type { InstancesLoadedDetail, SystemOneSpecError } from '../shared/system-one/index.js';
import {
  FALLBACK_TRIGGER_DIALECTS,
  formatTriggerDialectReason,
  lookupTriggerDialectLabel,
  type TriggerDialectCapability,
  type TriggerMatchRuleSpec,
  type TriggerRuleRowError,
} from './types.js';

/** Per-element UTF-8 byte cap for trigger match rules (`triggerrule.MaxMatchRuleBytes`). */
export const TRIGGER_SYSTEM_ONE_MAX_BYTES = 4096;

/** Trigger-oriented placeholder for the System One spec JSON editor. */
const TRIGGER_SYSTEM_ONE_PLACEHOLDER =
  '{"inputs":["event.type"],"spec":{"version":1,"questions":[...]}}';

/** Reachability and cost hint rendered in the help slot for `system_one` rows (J16 §2). */
export const SYSTEM_ONE_REACHABILITY_HINT =
  'Runs only when every earlier row passes; a model call per matching event; not evaluated in dry runs.';

/**
 * Closed unbound-instance copy passed to `<scion-system-one-instance-picker>`
 * in pool-bound REPLACING mode so the picker does not contradict the host
 * pool banner (ptone/scion#10372, UI-SH I1).
 */
export const SYSTEM_ONE_POOL_REPLACING_UNBOUND_HINT =
  'No instance selected yet; the pool stays bound until you pick one.';

/**
 * App-relative route template for the project System One instances settings
 * panel (ptone/scion#10188). Kept in one constant so it is easy to adjust if
 * System One's review changes the tab or path.
 */
export const PROJECT_SYSTEM_ONE_INSTANCES_SETTINGS_ROUTE =
  '/projects/{projectId}/integrations/system';

/** CLI command shown to users who can manage project System One instances. */
export const SYSTEM_ONE_ADD_INSTANCE_CLI = 'scion project system-one add <instance>';

/** Closed explanation rendered when System One has no usable instance for the project. */
export const SYSTEM_ONE_NO_USABLE_REASON_TEXT =
  'System One is unavailable because no enabled instance is allow-listed for this project.';

/** Closed remediation copy rendered for users without `ActionManageSystemOneInstances` (403). */
export const SYSTEM_ONE_ASK_ADMIN_HINT =
  'Ask a project admin to allow a System One instance for this project.';

/**
 * Closed neutral remediation copy rendered when permission cannot be determined
 * (e.g. 404 when `hub.message_policies` is off, network error, or probe pending).
 * Makes no permission claim and omits the settings link (fail-closed).
 */
export const SYSTEM_ONE_NEUTRAL_REMEDIATION_HINT = 'A project admin can allow an instance with';

/** Tri-state result of probing `GET /api/v1/projects/{id}/system-one/available-instances`. */
export type SystemOneManagePermissionState = 'allowed' | 'denied' | 'unknown';

/**
 * Builds the in-app path to the project's System One instances settings panel,
 * or null when `projectId` is empty. Uses an app-relative path so the router's
 * click interception handles the configured base path.
 */
export function buildProjectSystemOneInstancesSettingsPath(projectId: string): string | null {
  const trimmed = (projectId ?? '').trim();
  if (!trimmed) return null;
  return PROJECT_SYSTEM_ONE_INSTANCES_SETTINGS_ROUTE.replace(
    '{projectId}',
    encodeURIComponent(trimmed)
  );
}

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

function isPlainObject(val: unknown): val is Record<string, unknown> {
  return val !== null && typeof val === 'object' && !Array.isArray(val);
}

/**
 * Pure read-only helper that extracts the bound instance name from a System One
 * rule `expr` JSON string (`spec.binding.instance`, or `binding.instance` for
 * bare specs). Never mutates or re-serialises `expr`.
 */
export function readSystemOneSpecInstance(expr: string): string | undefined {
  const trimmed = (expr ?? '').trim();
  if (!trimmed) return undefined;
  let parsed: unknown;
  try {
    parsed = JSON.parse(trimmed);
  } catch {
    return undefined;
  }
  if (!isPlainObject(parsed)) return undefined;
  const specObj = isPlainObject(parsed['spec']) ? parsed['spec'] : parsed;
  const binding = specObj['binding'];
  if (!isPlainObject(binding)) return undefined;
  const inst = binding['instance'];
  if (typeof inst !== 'string') return undefined;
  const normalized = inst.trim();
  return normalized ? normalized : undefined;
}

/**
 * Pure read-only helper that extracts the bound pool name from a System One
 * rule `expr` JSON string (`spec.binding.pool`, or `binding.pool` for bare
 * specs). Never mutates or re-serialises `expr`.
 */
export function readSystemOneSpecPool(expr: string): string | undefined {
  const trimmed = (expr ?? '').trim();
  if (!trimmed) return undefined;
  let parsed: unknown;
  try {
    parsed = JSON.parse(trimmed);
  } catch {
    return undefined;
  }
  if (!isPlainObject(parsed)) return undefined;
  const specObj = isPlainObject(parsed['spec']) ? parsed['spec'] : parsed;
  const binding = specObj['binding'];
  if (!isPlainObject(binding)) return undefined;
  const pool = binding['pool'];
  if (typeof pool !== 'string') return undefined;
  const normalized = pool.trim();
  return normalized ? normalized : undefined;
}

/**
 * Writes or clears `spec.binding.instance` (or `binding.instance` for bare
 * specs) in a System One rule `expr` JSON string. Called ONLY when the user
 * explicitly changes the instance picker.
 *
 * - Preserves compact vs. indented style (`!trimmed.includes('\n')` -> compact,
 *   otherwise 2-space indent) and preserves a trailing newline (`\r\n` or `\n`)
 *   so picking an instance never inflates a compact spec past the 4,096-byte
 *   trigger element cap.
 * - Picking an instance replaces `binding` with `{ instance }` because
 *   `binding.instance` and `binding.pool` are mutually exclusive on the hub.
 * - Returns `expr` unchanged on invalid/non-object JSON, non-object `spec`,
 *   unrecognised root shape, or a no-op clear (no `instance` binding present).
 * - Known JSON round-trip limits: ECMAScript `JSON.parse`/`JSON.stringify`
 *   hoists integer-like object keys and collapses duplicate keys (the hub
 *   rejects duplicate JSON keys on save).
 */
export function writeSystemOneSpecInstance(expr: string, instanceRef: string | undefined): string {
  const raw = expr ?? '';
  const trimmed = raw.trim();
  const nextInst = typeof instanceRef === 'string' ? instanceRef.trim() : '';
  const isCompact = !trimmed.includes('\n');
  const trailingNewline = raw.endsWith('\r\n') ? '\r\n' : raw.endsWith('\n') ? '\n' : '';

  if (!trimmed) {
    if (!nextInst) return raw;
    const created = { spec: { version: 1, binding: { instance: nextInst }, questions: [] } };
    const serialized = isCompact ? JSON.stringify(created) : JSON.stringify(created, null, 2);
    return `${serialized}${trailingNewline}`;
  }

  let parsed: unknown;
  try {
    parsed = JSON.parse(trimmed);
  } catch {
    return raw;
  }
  if (!isPlainObject(parsed)) return raw;
  const root = parsed;

  let target: Record<string, unknown>;
  if (Object.prototype.hasOwnProperty.call(root, 'spec')) {
    if (!isPlainObject(root['spec'])) return raw;
    target = root['spec'];
  } else if (
    Object.prototype.hasOwnProperty.call(root, 'version') ||
    Object.prototype.hasOwnProperty.call(root, 'questions') ||
    Object.prototype.hasOwnProperty.call(root, 'binding')
  ) {
    target = root;
  } else {
    return raw;
  }

  if (nextInst) {
    // `binding.instance` and `binding.pool` are mutually exclusive; picking an
    // instance replaces the binding with `{ instance }` and drops any `pool`.
    target['binding'] = { instance: nextInst };
  } else {
    if (
      !isPlainObject(target['binding']) ||
      !Object.prototype.hasOwnProperty.call(target['binding'], 'instance')
    ) {
      return raw;
    }
    const remaining: Record<string, unknown> = { ...target['binding'] };
    delete remaining['instance'];
    if (Object.keys(remaining).length === 0) {
      delete target['binding'];
    } else {
      target['binding'] = remaining;
    }
  }

  const serialized = isCompact ? JSON.stringify(root) : JSON.stringify(root, null, 2);
  return `${serialized}${trailingNewline}`;
}

function toSystemOneSpecError(
  err: TriggerRuleRowError | undefined
): SystemOneSpecError | undefined {
  if (!err || !err.message) return undefined;
  const message = err.category ? `[${err.category}] ${err.message}` : err.message;
  return {
    ...(err.path !== undefined ? { path: err.path } : {}),
    ...(err.line !== undefined ? { line: err.line } : {}),
    ...(err.column !== undefined ? { column: err.column } : {}),
    message,
  };
}

function formatInstancesLoadedHint(info: InstancesLoadedDetail | null | undefined): string | null {
  if (!info || info.total === 0) return null;
  if (info.usable === 0) {
    return `No usable System One instance (0 of ${info.total} enabled and allow-listed for this project).`;
  }
  return `${info.usable} usable System One instance${info.usable === 1 ? '' : 's'} allow-listed for this project.`;
}

/**
 * Renders closed remediation guidance for System One "no usable instance"
 * states (ptone/scion#10187). Never interpolates server strings: all copy comes
 * from closed constants and `projectId` is URL-encoded into the single settings
 * route constant.
 *
 * - `'allowed'` (200): settings link + CLI command.
 * - `'denied'` (403): member copy ("Ask a project admin…"), no link, no CLI.
 * - `'unknown'` (404, network error, or pending): neutral copy with CLI only,
 *   no permission claim and no link (fail-closed).
 */
function renderSystemOneNoUsableRemediation(
  manageState: SystemOneManagePermissionState,
  projectId: string,
  includeReason: boolean
): TemplateResult {
  if (manageState === 'denied') {
    return includeReason
      ? html`${SYSTEM_ONE_NO_USABLE_REASON_TEXT} ${SYSTEM_ONE_ASK_ADMIN_HINT}`
      : html`${SYSTEM_ONE_ASK_ADMIN_HINT}`;
  }
  if (manageState === 'unknown') {
    return html`
      ${includeReason
        ? html`${SYSTEM_ONE_NO_USABLE_REASON_TEXT} `
        : nothing}${SYSTEM_ONE_NEUTRAL_REMEDIATION_HINT}
      <code class="system-one-cli">${SYSTEM_ONE_ADD_INSTANCE_CLI}</code>.
    `;
  }
  const settingsPath = buildProjectSystemOneInstancesSettingsPath(projectId);
  return html`
    ${includeReason ? html`${SYSTEM_ONE_NO_USABLE_REASON_TEXT} ` : nothing}${settingsPath
      ? html`Allow an instance in
          <a
            class="system-one-settings-link"
            href=${settingsPath}
            data-where-system-one-settings-link
            >System One instance settings</a
          >
          or run <code class="system-one-cli">${SYSTEM_ONE_ADD_INSTANCE_CLI}</code>.`
      : html`Run <code class="system-one-cli">${SYSTEM_ONE_ADD_INSTANCE_CLI}</code> to allow an
          instance.`}
  `;
}

/** Context passed to each per-dialect row renderer in `scion-trigger-where-editor`. */
export interface WhereDialectRenderContext extends StepBodyRenderContext<TriggerMatchRuleSpec> {
  /** Project ID for project-scoped row controls (e.g. `<scion-system-one-instance-picker>`). */
  projectId: string;
  /** Per-row compile/validation error from the hub (already cleared on structural edits). */
  error?: TriggerRuleRowError | undefined;
  /** Host-tracked summary from the last `instances-loaded` event for the current project. */
  instancesInfo?: InstancesLoadedDetail | null | undefined;
  /** True when server DIAL admission reports `system_one` unavailable with `no_usable_instance`. */
  systemOneNoUsableInstance?: boolean | undefined;
  /** Probed permission state for `ActionManageSystemOneInstances` in this project. */
  manageSystemOneState?: SystemOneManagePermissionState | undefined;
  /** Callback to update host-tracked `instances-loaded` state. */
  onInstancesLoaded?: ((detail: InstancesLoadedDetail) => void) | undefined;
  /** True when the user explicitly revealed the instance picker on a pool-bound row. */
  poolPickerRevealed?: boolean | undefined;
  /** Callback to reveal the instance picker for this pool-bound row in host state. */
  onRevealPoolPicker?: (() => void) | undefined;
  /** Callback to collapse the instance picker and keep the current pool binding. */
  onKeepPool?: (() => void) | undefined;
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
   * is supplied.
   */
  readonly?: boolean;
  /**
   * When true, this renderer displays `ctx.error` inside its own component, so
   * Base A's `.row-error` banner is suppressed to avoid duplicate error display.
   */
  handlesErrors?: boolean;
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

function renderWhereRuleBody(ctx: WhereDialectRenderContext): TemplateResult {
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
      @sl-input=${(e: Event): void => {
        if (readonly) return;
        const ta = e.target as HTMLTextAreaElement;
        onChange({ ...step, expr: ta.value });
      }}
    ></sl-textarea>
  `;
}

/**
 * J16-2 System One row renderer mounting the shared System One components
 * (`web/src/components/shared/system-one/`) across Base A's three per-row slots:
 * - `badge`: host-rendered dialect badge from the closed label map (I1).
 * - `detail`: `<scion-system-one-spec-editor>` with `.maxBytes=${4096}`,
 *   server error mapping, and read-only enforcement when non-admitted.
 * - `help`: `<scion-system-one-instance-picker>` bound to `spec.binding.instance`,
 *   reachability/cost hint, and host-tracked `instances-loaded` hint.
 *
 * TODO(P10): Wire the dry-run "Test" affordance to P10 `simulate` (where
 * System One rows report `not_evaluated` by design) once P10 A1 lands on main.
 */
export const SYSTEM_ONE_ROW_RENDERER: WhereDialectRowRenderer = {
  handlesErrors: true,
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
  detail: ({ step, index, readonly, nonAdmitted, admission, error, onChange }) => html`
    <div class="system-one-detail" data-where-system-one-detail=${index}>
      <scion-system-one-spec-editor
        .value=${step.expr}
        .errors=${toSystemOneSpecError(error)}
        .readonly=${readonly}
        .maxBytes=${TRIGGER_SYSTEM_ONE_MAX_BYTES}
        .placeholder=${TRIGGER_SYSTEM_ONE_PLACEHOLDER}
        data-where-system-one-spec=${index}
        @value-changed=${(e: CustomEvent<{ value: string }>): void => {
          if (readonly) return;
          onChange({ ...step, expr: e.detail.value });
        }}
      ></scion-system-one-spec-editor>
      ${nonAdmitted
        ? html`
            <div class="non-admitted-notice" data-where-non-admitted-notice=${index}>
              ${admission?.reason
                ? `This rule uses ${step.dialect} (${admission.reason}); edit it with the CLI or API.`
                : `This rule uses ${step.dialect}; edit it with the CLI or API.`}
            </div>
          `
        : nothing}
    </div>
  `,
  help: ({
    step,
    index,
    readonly,
    projectId,
    instancesInfo,
    systemOneNoUsableInstance,
    manageSystemOneState,
    onChange,
    onInstancesLoaded,
    poolPickerRevealed,
    onRevealPoolPicker,
    onKeepPool,
  }) => {
    const instancesHint = formatInstancesLoadedHint(instancesInfo);
    const manageState: SystemOneManagePermissionState = manageSystemOneState ?? 'unknown';
    // Never infer "no usable instance" for a non-admin member from the picker
    // alone (members get 403 on available-instances so picker usable is always 0
    // even when System One is admitted and working). Show row remediation only
    // when server DIAL reports `no_usable_instance`, or when an admin's picker
    // authoritatively reports 0 usable instances.
    const showRowRemediation =
      Boolean(systemOneNoUsableInstance) ||
      (manageState === 'allowed' &&
        instancesInfo !== null &&
        instancesInfo !== undefined &&
        instancesInfo.usable === 0);
    const boundInstance = readSystemOneSpecInstance(step.expr);
    const boundPool = !boundInstance ? readSystemOneSpecPool(step.expr) : undefined;
    const showPicker = !boundPool || (!readonly && Boolean(poolPickerRevealed));
    const poolReplacing = Boolean(boundPool) && showPicker;
    return html`
      <div class="system-one-help" data-where-system-one-help=${index}>
        ${boundPool
          ? html`
              <div class="pool-binding-row" data-where-system-one-pool-hint=${index}>
                <span
                  >${showPicker
                    ? `Pool ${boundPool} remains bound until you pick an instance, or Keep pool`
                    : `Bound to pool ${boundPool}`}</span
                >
                ${!readonly
                  ? showPicker
                    ? html`
                        <sl-button
                          size="small"
                          variant="default"
                          data-where-keep-pool=${index}
                          @click=${(): void => {
                            onKeepPool?.();
                          }}
                        >
                          Keep pool
                        </sl-button>
                      `
                    : html`
                        <sl-button
                          size="small"
                          variant="default"
                          data-where-use-instance=${index}
                          @click=${(): void => {
                            onRevealPoolPicker?.();
                          }}
                        >
                          Use an instance instead
                        </sl-button>
                      `
                  : nothing}
              </div>
            `
          : nothing}
        ${showPicker
          ? html`
              <scion-system-one-instance-picker
                .projectId=${projectId}
                .value=${boundInstance}
                .readonly=${readonly}
                .unboundHint=${poolReplacing ? SYSTEM_ONE_POOL_REPLACING_UNBOUND_HINT : undefined}
                data-where-system-one-picker=${index}
                @value-changed=${(e: CustomEvent<{ value: string | undefined }>): void => {
                  if (readonly) return;
                  const nextExpr = writeSystemOneSpecInstance(step.expr, e.detail.value);
                  if (nextExpr !== step.expr) {
                    onChange({ ...step, expr: nextExpr });
                  }
                }}
                @instances-loaded=${(e: CustomEvent<InstancesLoadedDetail>): void => {
                  onInstancesLoaded?.(e.detail);
                }}
              ></scion-system-one-instance-picker>
            `
          : nothing}
        <div class="system-one-hint" data-where-system-one-hint=${index}>
          ${SYSTEM_ONE_REACHABILITY_HINT}
        </div>
        ${showPicker && instancesHint
          ? html`
              <div class="system-one-hint" data-where-system-one-instances-hint=${index}>
                ${instancesHint}
              </div>
            `
          : nothing}
        ${showPicker && showRowRemediation
          ? html`
              <div class="system-one-hint" data-where-system-one-remediation=${index}>
                ${renderSystemOneNoUsableRemediation(manageState, projectId, !instancesHint)}
              </div>
            `
          : nothing}
      </div>
    `;
  },
};

export const DEFAULT_WHERE_DIALECT_RENDERERS: WhereDialectRendererMap = {
  cel: { body: renderWhereRuleBody },
  system_one: SYSTEM_ONE_ROW_RENDERER,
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
   * `DEFAULT_WHERE_DIALECT_RENDERERS`.
   */
  @property({ attribute: false })
  dialectRenderers?: Partial<WhereDialectRendererMap>;

  /** Host-tracked summary from `<scion-system-one-instance-picker>` `instances-loaded`. */
  @state()
  private systemOneInstancesInfo: InstancesLoadedDetail | null = null;

  /** Host-probed `ActionManageSystemOneInstances` state (`null` = not yet probed). */
  @state()
  private probedManageState: SystemOneManagePermissionState | null = null;

  private manageProbeProjectId = '';
  private manageProbeSeq = 0;

  /**
   * Host-tracked step keys where the user explicitly chose "Use an instance
   * instead" on a pool-bound `system_one` row, revealing the instance picker.
   */
  @state()
  private poolPickerRevealedKeys = new Set<number>();

  private readonly ctrl = new StepListEditorController<TriggerMatchRuleSpec>(this);

  static override styles = [
    stepListEditorStyles,
    autoResizeTextareaStyles,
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

      .system-one-detail,
      .system-one-help {
        display: flex;
        flex-direction: column;
        gap: 0.375rem;
        width: 100%;
      }

      .pool-binding-row {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        flex-wrap: wrap;
        font-size: 0.8125rem;
        color: var(--scion-text);
      }

      .non-admitted-notice,
      .system-one-hint {
        font-size: 0.75rem;
        color: var(--scion-text-muted);
      }

      .system-one-unavailable-hint {
        margin-top: 0.5rem;
        padding: 0.5rem 0.625rem;
        font-size: 0.75rem;
        color: var(--scion-text-muted);
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius-sm);
      }

      .system-one-settings-link {
        color: var(--scion-primary);
        text-decoration: underline;
      }

      .system-one-cli {
        font-family: var(--scion-font-mono);
        font-size: 0.75rem;
      }
    `,
  ];

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    if (this.probedManageState === null) {
      this.manageProbeProjectId = '';
    }
  }

  override willUpdate(changed: Map<string, unknown>): void {
    if (changed.has('projectId')) {
      this.systemOneInstancesInfo = null;
      this.probedManageState = null;
      this.manageProbeProjectId = '';
      this.manageProbeSeq++;
    }
  }

  override updated(): void {
    if (
      this.projectId &&
      this.needsManageInstancesSignal &&
      this.manageProbeProjectId !== this.projectId
    ) {
      void this.probeManageSystemOneInstances(this.projectId);
    }
  }

  private get hasSystemOneNoUsableInstance(): boolean {
    return this.admittedDialects.some(
      (d) => d.dialect === 'system_one' && !d.admitted && d.reason === 'no_usable_instance'
    );
  }

  private get needsManageInstancesSignal(): boolean {
    return (
      this.hasSystemOneNoUsableInstance ||
      (this.systemOneInstancesInfo !== null && this.systemOneInstancesInfo.usable === 0)
    );
  }

  private get effectiveManageSystemOneState(): SystemOneManagePermissionState {
    return this.probedManageState ?? 'unknown';
  }

  private async probeManageSystemOneInstances(projectId: string): Promise<void> {
    this.manageProbeProjectId = projectId;
    const seq = ++this.manageProbeSeq;
    const fetchOpts = { authErrors: 'caller' as const, suppressAccessDeniedToast: true };
    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(projectId)}/system-one/available-instances`,
        fetchOpts
      );
      if (!this.isConnected || seq !== this.manageProbeSeq || this.projectId !== projectId) {
        return;
      }
      if (res.ok) {
        this.probedManageState = 'allowed';
      } else if (res.status === 403) {
        this.probedManageState = 'denied';
      } else {
        this.probedManageState = 'unknown';
      }
    } catch {
      if (!this.isConnected || seq !== this.manageProbeSeq || this.projectId !== projectId) {
        return;
      }
      this.probedManageState = 'unknown';
    }
  }

  private emitRules(next: TriggerMatchRuleSpec[]): void {
    if (this.poolPickerRevealedKeys.size > 0) {
      const liveKeys = new Set<number>(
        next
          .filter(
            (r) =>
              r.dialect === 'system_one' &&
              !readSystemOneSpecInstance(r.expr) &&
              Boolean(readSystemOneSpecPool(r.expr))
          )
          .map((r) => this.ctrl.getStepKey(r))
      );
      let changed = false;
      const pruned = new Set<number>();
      for (const k of this.poolPickerRevealedKeys) {
        if (liveKeys.has(k)) {
          pruned.add(k);
        } else {
          changed = true;
        }
      }
      if (changed) {
        this.poolPickerRevealedKeys = pruned;
      }
    }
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
    const stepKey = this.ctrl.getStepKey(ctx.step);
    return {
      ...ctx,
      projectId: this.projectId,
      instancesInfo: this.systemOneInstancesInfo,
      systemOneNoUsableInstance: this.hasSystemOneNoUsableInstance,
      manageSystemOneState: this.effectiveManageSystemOneState,
      onInstancesLoaded: (detail: InstancesLoadedDetail): void => {
        this.systemOneInstancesInfo = detail;
      },
      poolPickerRevealed: this.poolPickerRevealedKeys.has(stepKey),
      onRevealPoolPicker: (): void => {
        if (this.poolPickerRevealedKeys.has(stepKey)) return;
        const next = new Set(this.poolPickerRevealedKeys);
        next.add(stepKey);
        this.poolPickerRevealedKeys = next;
      },
      onKeepPool: (): void => {
        if (!this.poolPickerRevealedKeys.has(stepKey)) return;
        const next = new Set(this.poolPickerRevealedKeys);
        next.delete(stepKey);
        this.poolPickerRevealedKeys = next;
      },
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

  override render(): TemplateResult {
    return html`
      ${renderStepListEditor<TriggerMatchRuleSpec>({
        controller: this.ctrl,
        steps: this.rules,
        admittedDialects: this.toStepAdmissions(),
        rowErrors: this.rowErrors,
        readonly: this.readonly,
        showDisabledDialects: true,
        suppressRowError: (step) => Boolean(this.getRowRenderer(step.dialect)?.handlesErrors),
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
      })}
      ${this.hasSystemOneNoUsableInstance
        ? html`
            <div class="system-one-unavailable-hint" data-where-system-one-unavailable>
              ${renderSystemOneNoUsableRemediation(
                this.effectiveManageSystemOneState,
                this.projectId,
                true
              )}
            </div>
          `
        : nothing}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-trigger-where-editor': ScionTriggerWhereEditor;
  }
}
