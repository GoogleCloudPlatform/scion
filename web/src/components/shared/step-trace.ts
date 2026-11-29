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
 * Shared consumer-neutral per-step trace / outcome viewer (`scion-step-trace`).
 *
 * Implements UI-SH rev 2 Component B + rev 3 §2a:
 * - Content-free by default: renders only consumer-mapped labels from closed
 *   vocabularies (`outcomeLabels`, `dialectLabels`, `roleLabels`,
 *   `reasonLabels`), validated operational IDs, and finite numbers. No fetches;
 *   no imports from triggers or System One code.
 * - Engine `class`, consumer `handling`, and overall `verdict` are separate
 *   fields, rendered in separate DOM elements.
 * - Unknown / unmapped tokens: any `class`, `handling`, `verdict`, `dialect`,
 *   `role`, or `reason` value missing from its consumer label map (own-property
 *   lookup) renders as a neutral `"unknown"` chip and never echoes the raw
 *   string in `textContent` or attributes. When `debugRawTokens` is explicitly
 *   enabled (`true`, default `false`), the raw token is exposed ONLY in a
 *   `data-debug-raw-token` attribute on the `"unknown"` chip, never in text.
 * - Optional `values` block (OFF by default): even when passed, renders ONLY
 *   fields explicitly declared in `STEP_TRACE_VALUE_ALLOWLIST` whose runtime
 *   values pass strict typed validation (closed enum, boolean, integer range,
 *   duration in ms, operational ID, lowercase hex hash). Free text (message,
 *   body, prompt, author, or strings disguised in numeric/ID fields) is dropped.
 * - Slots: `header` (consumer candidate/policy row) and per-step
 *   `step-detail-${step.index}` (keyed by `step.index`, which is stable in a
 *   trace; rendered in `expanded` mode). Each `step.index` must be unique per
 *   trace; duplicate indices are deduplicated (first entry wins) with a
 *   `console.warn` so duplicate same-named slots are never rendered.
 * - Events: `step-select` with `{ index: number }`, triggered by row click
 *   (ignoring clicks originating in slotted light-DOM content) or by the
 *   labelled focusable button via click / Enter / Space.
 *
 * Security sink inventory (content-free invariant — no untrusted free text may
 * reach DOM `textContent` or attributes):
 * 1. `values` block -> guarded by `filterAllowedTraceValues()` against
 *    `STEP_TRACE_VALUE_ALLOWLIST` (strict type/range/enum/id/hash checks;
 *    unknown keys and invalid values dropped without rendering key or value).
 * 2. `step.class`, `step.handling`, `verdict` -> guarded by `resolveOutcome()`
 *    against `outcomeLabels` (own-property lookup; misses render neutral
 *    `"unknown"` without echoing the raw token to text or attributes; `variant`
 *    is checked at runtime against `StepTraceVariant`).
 * 3. `step.dialect`, `step.role`, `step.reason` -> guarded by `resolveOutcome()`
 *    against consumer-supplied closed vocabularies (`dialectLabels`,
 *    `roleLabels`, `reasonLabels`, UI-SH rev 3 §2a). Unmapped tokens render as
 *    a neutral `"unknown"` chip; raw token is never emitted unless
 *    `debugRawTokens` is `true`, and then only in `data-debug-raw-token`.
 * 4. `step.id` -> guarded by `isValidTraceId()` (operational ID grammar;
 *    omitted if invalid).
 * 5. `step.provenance` -> string guarded by `isValidTraceId()`; object record
 *    guarded by `filterAllowedTraceValues()`.
 * 6. Numeric metadata (`through`, `decidingIndex`, `unexecuted`,
 *    `budgetRemainingMs`, `step.durationMs`) -> strict finite number / integer
 *    checks (`through >= 0`; ms values formatted as integers); non-numeric or
 *    out-of-range values ignored.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property } from 'lit/decorators.js';

export type StepTraceVariant = 'primary' | 'success' | 'neutral' | 'warning' | 'danger';

export type StepTraceMode = 'compact' | 'expanded';

/** Consumer label definition for an outcome token (`class`, `handling`, or `verdict`). */
export interface StepTraceOutcomeLabel {
  label: string;
  variant?: StepTraceVariant | undefined;
}

/** Consumer map from closed outcome token -> display label (or label + variant). */
export type StepTraceOutcomeLabels = Record<string, StepTraceOutcomeLabel | string>;

/** Per-step trace entry (union of Triggers `RuleTraceElement` and System One `ChainTraceElement`). */
export interface StepTraceStep {
  index: number;
  dialect: string;
  class: string;
  reason?: string | undefined;
  durationMs?: number | undefined;
  id?: string | undefined;
  role?: string | undefined;
  handling?: string | undefined;
  provenance?: string | Record<string, unknown> | undefined;
}

/**
 * Closed set of typed operational field kinds allowed in the optional `values`
 * block (mirrors `pkg/ruleengine/chain_trace.go` `TraceFieldKind`, plus
 * `duration_ms` for millisecond durations).
 *
 * Intentionally has NO free-string kind and NO "bounded printable" fallback.
 */
export type TraceValueFieldSpec =
  | { readonly kind: 'enum'; readonly enumValues: readonly string[] }
  | { readonly kind: 'bool' }
  | { readonly kind: 'int_range'; readonly min: number; readonly max: number }
  | { readonly kind: 'duration_ms'; readonly min: number; readonly max: number }
  | { readonly kind: 'id'; readonly maxLen: number }
  | { readonly kind: 'hash'; readonly minLen: number; readonly maxLen: number };

/**
 * Explicit allow-list of declared typed operational fields for the optional
 * `values` block (field name -> type specification).
 *
 * Any field not listed here (including `message`, `body`, `prompt`, `author`,
 * `text`, `content`, `payload`, `subject`, etc.) is dropped and never rendered.
 */
export const STEP_TRACE_VALUE_ALLOWLIST: Readonly<Record<string, TraceValueFieldSpec>> =
  Object.freeze({
    // Closed enum tokens
    outcome: {
      kind: 'enum',
      enumValues: [
        'matched',
        'no_match',
        'uncertain',
        'failed',
        'not_evaluated',
        'ok',
        'abstain',
        'error',
        'pass',
        'fail',
        'allow',
        'deny',
        'escalate',
        'block',
        'warn',
        'skip',
        'skipped',
      ],
    },
    domain: { kind: 'enum', enumValues: ['inline', 'io'] },
    kind: { kind: 'enum', enumValues: ['filter', 'subject', 'judgment'] },
    decision: {
      kind: 'enum',
      enumValues: [
        'allow',
        'deny',
        'escalate',
        'warn',
        'block',
        'pass',
        'fail',
        'abstain',
        'uncertain',
      ],
    },
    source: {
      kind: 'enum',
      enumValues: [
        'webhook',
        'schedule',
        'manual',
        'internal',
        'message',
        'event',
        'system',
        'api',
      ],
    },

    // Booleans
    cached: { kind: 'bool' },
    short_circuited: { kind: 'bool' },
    truncated: { kind: 'bool' },
    dry_run: { kind: 'bool' },

    // Bounded integers (strict typeof === 'number' && Number.isInteger)
    attempt: { kind: 'int_range', min: 0, max: 1000 },
    evaluated_count: { kind: 'int_range', min: 0, max: 10000 },
    unexecuted_count: { kind: 'int_range', min: 0, max: 10000 },
    rule_count: { kind: 'int_range', min: 0, max: 10000 },
    status_code: { kind: 'int_range', min: 100, max: 599 },
    exit_code: { kind: 'int_range', min: -128, max: 255 },
    token_count: { kind: 'int_range', min: 0, max: 10_000_000 },
    cost_units: { kind: 'int_range', min: 0, max: 100_000_000 },

    // Durations in milliseconds (strict finite number >= min && <= max)
    latency_ms: { kind: 'duration_ms', min: 0, max: 3_600_000 },
    duration_ms: { kind: 'duration_ms', min: 0, max: 3_600_000 },
    budget_ms: { kind: 'duration_ms', min: 0, max: 3_600_000 },
    budget_remaining_ms: { kind: 'duration_ms', min: 0, max: 3_600_000 },
    inline_budget_remaining_ms: { kind: 'duration_ms', min: 0, max: 3_600_000 },
    io_budget_remaining_ms: { kind: 'duration_ms', min: 0, max: 3_600_000 },

    // Operational IDs (strict ^[A-Za-z0-9][A-Za-z0-9._:-]*$, no whitespace)
    instance_id: { kind: 'id', maxLen: 128 },
    policy_id: { kind: 'id', maxLen: 128 },
    rule_id: { kind: 'id', maxLen: 128 },
    trigger_id: { kind: 'id', maxLen: 128 },
    event_id: { kind: 'id', maxLen: 128 },
    fire_id: { kind: 'id', maxLen: 128 },
    group_id: { kind: 'id', maxLen: 128 },
    model_id: { kind: 'id', maxLen: 128 },
    step_id: { kind: 'id', maxLen: 128 },

    // Lowercase hex hashes
    spec_hash: { kind: 'hash', minLen: 8, maxLen: 64 },
    config_hash: { kind: 'hash', minLen: 8, maxLen: 64 },
  });

const TRACE_ID_RE = /^[A-Za-z0-9][A-Za-z0-9._:-]*$/;
const LOWER_HEX_RE = /^[0-9a-f]+$/;
const MAX_DEBUG_RAW_TOKEN_LEN = 128;
const VALID_STEP_TRACE_VARIANTS: ReadonlySet<string> = new Set<StepTraceVariant>([
  'primary',
  'success',
  'neutral',
  'warning',
  'danger',
]);

/** Matches `pkg/ruleengine/chain_trace.go` `isValidTraceID`: operational handles with no whitespace or control chars. */
export function isValidTraceId(val: unknown, maxLen = 128): val is string {
  return (
    typeof val === 'string' && val.length >= 1 && val.length <= maxLen && TRACE_ID_RE.test(val)
  );
}

export interface AllowedTraceValueEntry {
  key: string;
  formatted: string;
}

/**
 * Validates a single operational field value against its declared
 * `TraceValueFieldSpec`. Returns the safe formatted string, or `null` if invalid.
 */
export function validateTraceFieldValue(spec: TraceValueFieldSpec, raw: unknown): string | null {
  switch (spec.kind) {
    case 'enum':
      if (typeof raw !== 'string') return null;
      return spec.enumValues.includes(raw) ? raw : null;

    case 'bool':
      if (typeof raw !== 'boolean') return null;
      return raw ? 'true' : 'false';

    case 'int_range':
      if (typeof raw !== 'number' || !Number.isInteger(raw)) return null;
      if (raw < spec.min || raw > spec.max) return null;
      return String(raw);

    case 'duration_ms':
      if (typeof raw !== 'number' || !Number.isFinite(raw)) return null;
      if (raw < spec.min || raw > spec.max) return null;
      return `${Math.round(raw)}ms`;

    case 'id':
      return isValidTraceId(raw, spec.maxLen) ? raw : null;

    case 'hash':
      if (typeof raw !== 'string') return null;
      if (raw.length < spec.minLen || raw.length > spec.maxLen) return null;
      return LOWER_HEX_RE.test(raw) ? raw : null;
  }
}

/**
 * Projects a consumer-supplied `values` record through `STEP_TRACE_VALUE_ALLOWLIST`.
 * Undeclared keys and values failing strict typed validation are dropped.
 */
export function filterAllowedTraceValues(
  values: Record<string, unknown> | undefined | null
): AllowedTraceValueEntry[] {
  if (!values || typeof values !== 'object' || Array.isArray(values)) {
    return [];
  }
  const entries: AllowedTraceValueEntry[] = [];
  for (const key of Object.keys(values)) {
    if (!Object.prototype.hasOwnProperty.call(STEP_TRACE_VALUE_ALLOWLIST, key)) {
      continue;
    }
    const spec = STEP_TRACE_VALUE_ALLOWLIST[key];
    const formatted = validateTraceFieldValue(spec, values[key]);
    if (formatted !== null) {
      entries.push({ key, formatted });
    }
  }
  return entries;
}

export interface ResolvedOutcomeChip {
  label: string;
  variant: StepTraceVariant;
  known: boolean;
  token?: string;
}

/**
 * Resolves a `class`, `handling`, or `verdict` token against `outcomeLabels`.
 *
 * Rule (UI-SH rev 2): own-property lookup in `outcomeLabels`. If the token is
 * missing (or empty/non-string), returns a neutral `"unknown"` chip and never
 * echoes the raw string in `label` or `token`.
 */
export function resolveOutcome(
  rawToken: unknown,
  outcomeLabels: StepTraceOutcomeLabels | undefined
): ResolvedOutcomeChip {
  if (
    typeof rawToken === 'string' &&
    rawToken.length > 0 &&
    outcomeLabels &&
    Object.prototype.hasOwnProperty.call(outcomeLabels, rawToken)
  ) {
    const mapped = outcomeLabels[rawToken];
    if (typeof mapped === 'string' && mapped.length > 0) {
      return { label: mapped, variant: 'neutral', known: true, token: rawToken };
    }
    if (mapped && typeof mapped === 'object' && typeof mapped.label === 'string' && mapped.label) {
      const variant: StepTraceVariant =
        typeof mapped.variant === 'string' && VALID_STEP_TRACE_VARIANTS.has(mapped.variant)
          ? mapped.variant
          : 'neutral';
      return {
        label: mapped.label,
        variant,
        known: true,
        token: rawToken,
      };
    }
  }
  return { label: 'unknown', variant: 'neutral', known: false };
}

interface TraceDisplayRow {
  index: number;
  unexecuted: boolean;
  step?: StepTraceStep;
}

export const stepTraceStyles = css`
  :host {
    display: block;
    color: var(--scion-text);
  }

  .trace-container {
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
    padding: 0.75rem;
    background: var(--scion-surface);
    border: 1px solid var(--scion-border);
    border-radius: var(--scion-radius);
  }

  .trace-container[data-mode='compact'] {
    padding: 0.5rem;
    gap: 0.375rem;
  }

  .trace-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    flex-wrap: wrap;
  }

  .trace-summary {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    flex-wrap: wrap;
    font-size: 0.75rem;
    color: var(--scion-text-secondary);
  }

  .summary-item {
    display: inline-flex;
    align-items: center;
    gap: 0.25rem;
  }

  .summary-label {
    color: var(--scion-text-muted);
  }

  .summary-value {
    font-family: var(--scion-font-mono);
    font-weight: 600;
    color: var(--scion-text);
  }

  .empty-note {
    font-size: 0.8125rem;
    color: var(--scion-text-muted);
    padding: 0.5rem 0.75rem;
    background: var(--scion-bg-subtle);
    border: 1px dashed var(--scion-border);
    border-radius: var(--scion-radius-sm);
  }

  .step-list {
    display: flex;
    flex-direction: column;
    gap: 0.375rem;
  }

  .trace-container[data-mode='compact'] .step-list {
    flex-direction: row;
    flex-wrap: wrap;
    gap: 0.375rem;
  }

  .step-row {
    display: flex;
    flex-direction: column;
    gap: 0.375rem;
    padding: 0.5rem 0.625rem;
    background: var(--scion-bg-subtle);
    border: 1px solid var(--scion-border);
    border-radius: var(--scion-radius-sm);
    cursor: pointer;
  }

  .step-row:hover {
    border-color: var(--scion-border-hover);
  }

  .step-row.is-deciding {
    border-color: var(--scion-border-active);
    background: var(--scion-primary-tint);
  }

  .step-row.is-unexecuted {
    border-style: dashed;
    opacity: 0.78;
  }

  .trace-container[data-mode='compact'] .step-row {
    padding: 0.25rem 0.5rem;
    flex-direction: row;
    align-items: center;
  }

  .step-row-main {
    display: flex;
    align-items: center;
    gap: 0.375rem;
    flex-wrap: wrap;
  }

  .step-index-btn {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    min-width: 1.5rem;
    height: 1.5rem;
    padding: 0 0.375rem;
    font-size: 0.75rem;
    font-weight: 600;
    font-family: var(--scion-font-mono);
    color: var(--scion-text-secondary);
    background: var(--scion-surface);
    border: 1px solid var(--scion-border);
    border-radius: var(--scion-radius-sm);
    cursor: pointer;
  }

  .step-index-btn:focus-visible {
    outline: 2px solid var(--scion-border-active);
    outline-offset: 1px;
  }

  .dialect-tag {
    display: inline-flex;
    align-items: center;
    padding: 0.125rem 0.375rem;
    font-size: 0.75rem;
    font-weight: 600;
    font-family: var(--scion-font-mono);
    color: var(--scion-text);
    background: var(--scion-surface);
    border: 1px solid var(--scion-border);
    border-radius: var(--scion-radius-sm);
  }

  .role-badge,
  .step-id {
    display: inline-flex;
    align-items: center;
    padding: 0.125rem 0.375rem;
    font-size: 0.75rem;
    color: var(--scion-text-secondary);
    background: var(--scion-surface);
    border: 1px solid var(--scion-border);
    border-radius: var(--scion-radius-sm);
  }

  .step-id {
    font-family: var(--scion-font-mono);
  }

  .outcome-chip {
    display: inline-flex;
    align-items: center;
    padding: 0.125rem 0.5rem;
    font-size: 0.75rem;
    font-weight: 600;
    border-radius: var(--scion-radius-sm);
    background: var(--scion-badge-neutral-bg);
    color: var(--scion-badge-neutral-text);
  }

  .outcome-chip[data-variant='primary'] {
    background: var(--scion-badge-primary-bg);
    color: var(--scion-badge-primary-text);
  }

  .outcome-chip[data-variant='success'] {
    background: var(--scion-badge-success-bg);
    color: var(--scion-badge-success-text);
  }

  .outcome-chip[data-variant='warning'] {
    background: var(--scion-badge-warning-bg);
    color: var(--scion-badge-warning-text);
  }

  .outcome-chip[data-variant='danger'] {
    background: var(--scion-badge-danger-bg);
    color: var(--scion-badge-danger-text);
  }

  .deciding-badge {
    display: inline-flex;
    align-items: center;
    padding: 0.125rem 0.375rem;
    font-size: 0.6875rem;
    font-weight: 600;
    text-transform: uppercase;
    letter-spacing: 0.03em;
    color: var(--scion-badge-primary-text);
    background: var(--scion-badge-primary-bg);
    border-radius: var(--scion-radius-sm);
  }

  .field-group {
    display: inline-flex;
    align-items: center;
    gap: 0.25rem;
    font-size: 0.75rem;
  }

  .field-label {
    color: var(--scion-text-muted);
  }

  .step-meta {
    display: flex;
    align-items: center;
    gap: 0.625rem;
    flex-wrap: wrap;
    font-size: 0.75rem;
    color: var(--scion-text-secondary);
    padding-left: 1.875rem;
  }

  .mono-token {
    font-family: var(--scion-font-mono);
  }

  .values-block {
    padding: 0.5rem 0.625rem;
    background: var(--scion-bg-subtle);
    border: 1px solid var(--scion-border);
    border-radius: var(--scion-radius-sm);
  }

  .values-heading {
    font-size: 0.75rem;
    font-weight: 600;
    color: var(--scion-text-secondary);
    margin: 0 0 0.375rem 0;
  }

  .values-list {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(11rem, 1fr));
    gap: 0.25rem 0.75rem;
    margin: 0;
    font-size: 0.75rem;
  }

  .value-entry {
    display: flex;
    align-items: baseline;
    gap: 0.375rem;
  }

  .value-entry dt {
    color: var(--scion-text-muted);
    font-family: var(--scion-font-mono);
  }

  .value-entry dd {
    margin: 0;
    font-family: var(--scion-font-mono);
    font-weight: 600;
    color: var(--scion-text);
  }
`;

@customElement('scion-step-trace')
export class ScionStepTrace extends LitElement {
  /** Executed step entries from the trace. */
  @property({ type: Array })
  steps: readonly StepTraceStep[] = [];

  /** Number of steps evaluated (or through-index), if reported. */
  @property({ type: Number })
  through?: number;

  /** `step.index` of the deciding step, if any. */
  @property({ type: Number })
  decidingIndex?: number;

  /** Indices of steps that were not executed. */
  @property({ type: Array })
  unexecuted: readonly number[] = [];

  /** Remaining evaluation budget in milliseconds, if reported. */
  @property({ type: Number })
  budgetRemainingMs?: number;

  /** Overall consumer verdict token (separate from per-step `class` and `handling`). */
  @property({ type: String })
  verdict?: string;

  /** Consumer map from closed outcome token -> display label/variant. */
  @property({ type: Object })
  outcomeLabels: StepTraceOutcomeLabels = {};

  /** Consumer map from closed reason token -> display label/variant (UI-SH rev 3 §2a). */
  @property({ type: Object })
  reasonLabels: StepTraceOutcomeLabels = {};

  /** Consumer map from closed role token -> display label/variant (UI-SH rev 3 §2a). */
  @property({ type: Object })
  roleLabels: StepTraceOutcomeLabels = {};

  /** Consumer map from closed dialect token -> display label/variant (UI-SH rev 3 §2a). */
  @property({ type: Object })
  dialectLabels: StepTraceOutcomeLabels = {};

  /**
   * Opt-in debug flag (default `false`, JS-property-only via `attribute: false`
   * so HTML attributes like `debugrawtokens="false"` cannot enable it): when
   * `true`, unmapped tokens expose their raw string (truncated to 128 chars)
   * ONLY in `data-debug-raw-token` on the `"unknown"` chip (never in `textContent`).
   */
  @property({ attribute: false })
  debugRawTokens = false;

  /** Display density: `compact` or `expanded`. */
  @property({ type: String })
  mode: StepTraceMode = 'expanded';

  /**
   * Optional operational values block (OFF by default).
   * Only fields declared in `STEP_TRACE_VALUE_ALLOWLIST` with valid typed
   * values are rendered; all other keys and invalid values are dropped.
   */
  @property({ type: Object })
  values?: Record<string, unknown>;

  static override styles = stepTraceStyles;

  private emitSelect(index: number): void {
    this.dispatchEvent(
      new CustomEvent<{ index: number }>('step-select', {
        detail: { index },
        bubbles: true,
        composed: true,
      })
    );
  }

  private isFromSlottedContent(e: Event): boolean {
    const path = typeof e.composedPath === 'function' ? e.composedPath() : [];
    const origin = path.length > 0 ? path[0] : e.target;
    return origin instanceof Node && origin.getRootNode() !== this.renderRoot;
  }

  private buildRows(): TraceDisplayRow[] {
    const unexecSet = new Set<number>();
    for (const idx of this.unexecuted ?? []) {
      if (typeof idx === 'number' && Number.isInteger(idx)) {
        unexecSet.add(idx);
      }
    }

    const rows: TraceDisplayRow[] = [];
    const seen = new Set<number>();

    for (const step of this.steps ?? []) {
      if (typeof step.index !== 'number' || !Number.isInteger(step.index)) {
        continue;
      }
      if (seen.has(step.index)) {
        console.warn(`scion-step-trace: ignoring duplicate step.index ${step.index}`);
        continue;
      }
      seen.add(step.index);
      rows.push({
        index: step.index,
        unexecuted: unexecSet.has(step.index),
        step,
      });
    }

    for (const idx of unexecSet) {
      if (!seen.has(idx)) {
        rows.push({ index: idx, unexecuted: true });
      }
    }

    rows.sort((a, b) => a.index - b.index);
    return rows;
  }

  private renderTokenChip(
    rawToken: unknown,
    labels: StepTraceOutcomeLabels | undefined,
    roleAttr:
      | 'data-step-class'
      | 'data-step-handling'
      | 'data-trace-verdict'
      | 'data-step-dialect'
      | 'data-step-role'
      | 'data-step-reason'
  ): TemplateResult {
    const resolved = resolveOutcome(rawToken, labels);
    const debugRaw =
      this.debugRawTokens && !resolved.known && typeof rawToken === 'string' && rawToken.length > 0
        ? rawToken.slice(0, MAX_DEBUG_RAW_TOKEN_LEN)
        : nothing;
    const tokenAttr = resolved.known && resolved.token ? resolved.token : 'unknown';
    return html`
      <span
        class="outcome-chip"
        data-variant=${resolved.variant}
        data-outcome-token=${tokenAttr}
        ?data-unknown-token=${!resolved.known}
        data-debug-raw-token=${debugRaw}
        ?data-step-class=${roleAttr === 'data-step-class'}
        ?data-step-handling=${roleAttr === 'data-step-handling'}
        ?data-trace-verdict=${roleAttr === 'data-trace-verdict'}
        data-step-dialect=${roleAttr === 'data-step-dialect' ? tokenAttr : nothing}
        data-step-role=${roleAttr === 'data-step-role' ? tokenAttr : nothing}
        ?data-step-reason=${roleAttr === 'data-step-reason'}
        >${resolved.label}</span
      >
    `;
  }

  private renderOutcomeChip(
    rawToken: unknown,
    roleAttr: 'data-step-class' | 'data-step-handling' | 'data-trace-verdict'
  ): TemplateResult {
    return this.renderTokenChip(rawToken, this.outcomeLabels, roleAttr);
  }

  private renderProvenance(
    provenance: StepTraceStep['provenance']
  ): TemplateResult | typeof nothing {
    if (provenance === undefined || provenance === null) return nothing;
    if (typeof provenance === 'string') {
      if (!isValidTraceId(provenance, 128)) return nothing;
      return html`
        <span class="field-group" data-step-provenance>
          <span class="field-label">provenance:</span>
          <span class="mono-token">${provenance}</span>
        </span>
      `;
    }
    if (typeof provenance === 'object' && !Array.isArray(provenance)) {
      const allowed = filterAllowedTraceValues(provenance);
      if (allowed.length === 0) return nothing;
      return html`
        <span class="field-group" data-step-provenance>
          <span class="field-label">provenance:</span>
          <span class="mono-token">${allowed.map((e) => `${e.key}=${e.formatted}`).join(' ')}</span>
        </span>
      `;
    }
    return nothing;
  }

  private renderRow(row: TraceDisplayRow, compact: boolean): TemplateResult {
    const isDeciding =
      typeof this.decidingIndex === 'number' &&
      Number.isInteger(this.decidingIndex) &&
      row.index === this.decidingIndex;
    const step = row.step;
    const hasDialect = step !== undefined && step.dialect !== undefined && step.dialect !== '';
    const hasRole = step !== undefined && step.role !== undefined && step.role !== '';
    const stepId = step && isValidTraceId(step.id, 128) ? step.id : undefined;
    const hasReason = step !== undefined && step.reason !== undefined && step.reason !== '';
    const durationMs =
      step &&
      typeof step.durationMs === 'number' &&
      Number.isFinite(step.durationMs) &&
      step.durationMs >= 0
        ? step.durationMs
        : undefined;

    return html`
      <div
        class="step-row ${isDeciding ? 'is-deciding' : ''} ${row.unexecuted ? 'is-unexecuted' : ''}"
        data-step-row=${row.index}
        ?data-step-deciding=${isDeciding}
        ?data-step-unexecuted=${row.unexecuted}
        @click=${(e: Event): void => {
          if (this.isFromSlottedContent(e)) return;
          this.emitSelect(row.index);
        }}
      >
        <div class="step-row-main">
          <button
            type="button"
            class="step-index-btn"
            aria-label=${`Select step ${row.index}`}
            data-step-select=${row.index}
            @click=${(e: Event): void => {
              e.stopPropagation();
              this.emitSelect(row.index);
            }}
            @keydown=${(e: KeyboardEvent): void => {
              if (e.key === 'Enter' || e.key === ' ') {
                e.preventDefault();
                e.stopPropagation();
                this.emitSelect(row.index);
              }
            }}
          >
            #${row.index}
          </button>
          ${hasRole ? this.renderTokenChip(step.role, this.roleLabels, 'data-step-role') : nothing}
          ${hasDialect
            ? this.renderTokenChip(step.dialect, this.dialectLabels, 'data-step-dialect')
            : nothing}
          ${row.unexecuted
            ? html`
                <span class="outcome-chip" data-variant="neutral" data-step-not-run>Not run</span>
              `
            : step
              ? this.renderOutcomeChip(step.class, 'data-step-class')
              : nothing}
          ${!row.unexecuted && step && step.handling !== undefined && step.handling !== ''
            ? html`
                <span class="field-group" data-step-handling-group>
                  <span class="field-label">handling:</span>
                  ${this.renderOutcomeChip(step.handling, 'data-step-handling')}
                </span>
              `
            : nothing}
          ${isDeciding ? html`<span class="deciding-badge">Deciding</span>` : nothing}
          ${!compact && stepId
            ? html`<span class="step-id" data-step-id=${stepId}>${stepId}</span>`
            : nothing}
        </div>
        ${!compact && !row.unexecuted && step
          ? html`
              ${hasReason || durationMs !== undefined || step.provenance !== undefined
                ? html`
                    <div class="step-meta" data-step-meta=${row.index}>
                      ${hasReason
                        ? html`
                            <span class="field-group">
                              <span class="field-label">reason:</span>
                              ${this.renderTokenChip(
                                step.reason,
                                this.reasonLabels,
                                'data-step-reason'
                              )}
                            </span>
                          `
                        : nothing}
                      ${durationMs !== undefined
                        ? html`
                            <span class="field-group" data-step-duration>
                              <span class="field-label">duration:</span>
                              <span class="mono-token">${Math.round(durationMs)}ms</span>
                            </span>
                          `
                        : nothing}
                      ${this.renderProvenance(step.provenance)}
                    </div>
                  `
                : nothing}
              <slot name="step-detail-${row.index}"></slot>
            `
          : !compact && row.unexecuted
            ? html`<slot name="step-detail-${row.index}"></slot>`
            : nothing}
      </div>
    `;
  }

  private renderValuesBlock(): TemplateResult | typeof nothing {
    if (this.values === undefined || this.values === null) {
      return nothing;
    }
    const allowed = filterAllowedTraceValues(this.values);
    if (allowed.length === 0) {
      return nothing;
    }
    return html`
      <section class="values-block" data-trace-values aria-label="Operational trace values">
        <h4 class="values-heading">Operational values</h4>
        <dl class="values-list">
          ${allowed.map(
            (entry) => html`
              <div class="value-entry" data-trace-value-key=${entry.key}>
                <dt>${entry.key}</dt>
                <dd>${entry.formatted}</dd>
              </div>
            `
          )}
        </dl>
      </section>
    `;
  }

  override render(): TemplateResult {
    const compact = this.mode === 'compact';
    const rows = this.buildRows();
    const hasThrough =
      typeof this.through === 'number' && Number.isInteger(this.through) && this.through >= 0;
    const hasBudget =
      typeof this.budgetRemainingMs === 'number' &&
      Number.isFinite(this.budgetRemainingMs) &&
      this.budgetRemainingMs >= 0;
    const hasVerdict = this.verdict !== undefined && this.verdict !== '';

    return html`
      <div class="trace-container" data-mode=${compact ? 'compact' : 'expanded'}>
        <div class="trace-header">
          <slot name="header"></slot>
          ${hasVerdict || hasThrough || hasBudget
            ? html`
                <div class="trace-summary" data-trace-summary>
                  ${hasVerdict
                    ? html`
                        <span class="summary-item" data-trace-verdict-group>
                          <span class="summary-label">Verdict:</span>
                          ${this.renderOutcomeChip(this.verdict, 'data-trace-verdict')}
                        </span>
                      `
                    : nothing}
                  ${hasThrough
                    ? html`
                        <span class="summary-item" data-trace-through>
                          <span class="summary-label">Through:</span>
                          <span class="summary-value">${this.through}</span>
                        </span>
                      `
                    : nothing}
                  ${hasBudget
                    ? html`
                        <span class="summary-item" data-trace-budget>
                          <span class="summary-label">Budget left:</span>
                          <span class="summary-value"
                            >${Math.round(this.budgetRemainingMs!)}ms</span
                          >
                        </span>
                      `
                    : nothing}
                </div>
              `
            : nothing}
        </div>
        ${rows.length === 0
          ? html`<div class="empty-note" data-trace-empty>No trace steps recorded.</div>`
          : html`
              <div class="step-list" data-trace-steps>
                ${rows.map((row) => this.renderRow(row, compact))}
              </div>
            `}
        ${this.renderValuesBlock()}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-step-trace': ScionStepTrace;
  }
}
