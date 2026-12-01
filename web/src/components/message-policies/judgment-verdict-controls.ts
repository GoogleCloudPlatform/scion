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
 * Typed `verdict_mapping` controls and pure helpers for System One judgment steps (U2b).
 *
 * Invariants:
 * - Zero expression text: every field is a typed control mapping directly to
 *   `steps[i].verdict_mapping.{question, answer_match.bool|choice, metric, op, threshold, verdict, floor}`.
 * - Questions are extracted from the step's own System One spec JSON (`binary` / `choice` only;
 *   `score` questions are excluded per PV9).
 * - Metric list is derived strictly from server metadata: portable metrics from
 *   `chain_authoring.judgment_mapping.portable_metrics` gated by instance
 *   `distributionCompleteness[questionType]` (`complete` | `partial`), plus
 *   instance `nativeMetrics`. Non-binder fallback offers portable metrics plus
 *   free-text native metric name (no metric speculation).
 * - Availability badges distinguish `discovered`, `enabled`, `allowlisted`, and
 *   `usable` (`allowlisted && enabled && systemOneEnabled`). A disabled instance
 *   is never shown as usable.
 * - NO calibration badge is rendered (EM resolution #7).
 * - C1 overlap check computes the effective range for same-metric floor + threshold
 *   and blocks save ONLY when that intersection is empty. Cross-metric floors
 *   display both conditions without blocking.
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { EMPTY_JUDGMENT_MAPPING } from './capabilities.js';
import type {
  ChainAuthoringJudgmentMapping,
  MessagePolicyMetricFloor,
  MessagePolicyVerdictMapping,
  NativeMetricDecl,
  PortableMetricDecl,
  PortableMetricDirection,
  SystemOneAvailableInstanceMeta,
  VerdictMappingOp,
  VerdictMappingVerdict,
} from './types.js';

export type JudgmentQuestionType = 'binary' | 'choice';

export interface ParsedSpecQuestion {
  readonly id: string;
  readonly type: JudgmentQuestionType;
  readonly options: readonly string[];
}

export interface ParsedJudgmentSpec {
  readonly valid: boolean;
  readonly boundInstance?: string | undefined;
  readonly questions: readonly ParsedSpecQuestion[];
}

export interface AvailableMetricOption {
  readonly name: string;
  readonly kind: 'portable' | 'native';
  readonly unit: string;
  readonly min: number;
  readonly max: number;
  readonly direction?: PortableMetricDirection | undefined;
  readonly higherMeans?: string | undefined;
  readonly source?: string | undefined;
  readonly undocumented: boolean;
}

export interface InstanceAvailabilityState {
  readonly name: string;
  readonly discovered: boolean;
  readonly enabled?: boolean | undefined;
  readonly allowlisted: boolean;
  readonly usable: boolean;
}

export interface MetricOverlapResult {
  readonly kind: 'no_floor' | 'same_metric' | 'cross_metric';
  readonly empty: boolean;
  readonly rangeLabel: string;
}

const DEFAULT_OPS: readonly VerdictMappingOp[] = ['>=', '>', '<=', '<'];
const DEFAULT_VERDICTS: readonly VerdictMappingVerdict[] = ['reject', 'skip_policy'];
const CUSTOM_METRIC_SENTINEL = '__custom_native__';

/**
 * Normalizes a step's `system_one` value (JSON string or parsed object) into a
 * formatted JSON string for `<scion-system-one-spec-editor>`.
 */
export function stringifySystemOneSpec(raw: unknown): string {
  if (typeof raw === 'string') return raw;
  if (raw === null || raw === undefined) return '';
  try {
    return JSON.stringify(raw, null, 2);
  } catch {
    return '';
  }
}

/**
 * Extracts `binding.instance` and binary/choice `questions[]` from a System One
 * spec (JSON string or parsed object). Score questions are intentionally omitted.
 */
export function parseJudgmentSpec(raw: unknown): ParsedJudgmentSpec {
  let obj: Record<string, unknown> | null = null;
  if (typeof raw === 'string') {
    const trimmed = raw.trim();
    if (!trimmed) return { valid: false, questions: [] };
    try {
      const parsed: unknown = JSON.parse(trimmed);
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        obj = parsed as Record<string, unknown>;
      }
    } catch {
      return { valid: false, questions: [] };
    }
  } else if (raw && typeof raw === 'object' && !Array.isArray(raw)) {
    obj = raw as Record<string, unknown>;
  }

  if (!obj) return { valid: false, questions: [] };

  const specObj =
    obj.spec && typeof obj.spec === 'object' && !Array.isArray(obj.spec)
      ? (obj.spec as Record<string, unknown>)
      : obj;

  let boundInstance: string | undefined;
  const bindingCandidates = [specObj.binding, obj.binding];
  for (const b of bindingCandidates) {
    if (b && typeof b === 'object' && !Array.isArray(b)) {
      const inst = (b as Record<string, unknown>).instance;
      if (typeof inst === 'string' && inst.trim()) {
        boundInstance = inst.trim();
        break;
      }
    }
  }

  const rawQuestions = Array.isArray(specObj.questions)
    ? specObj.questions
    : Array.isArray(obj.questions)
      ? obj.questions
      : [];

  const questions: ParsedSpecQuestion[] = [];
  const seenIds = new Set<string>();
  for (const item of rawQuestions) {
    if (!item || typeof item !== 'object' || Array.isArray(item)) continue;
    const rec = item as Record<string, unknown>;
    const id = typeof rec.id === 'string' ? rec.id.trim() : '';
    const rawType = typeof rec.type === 'string' ? rec.type.trim().toLowerCase() : '';
    if (!id || seenIds.has(id)) continue;

    let qType: JudgmentQuestionType;
    if (rawType === 'binary' || rawType === 'bool') {
      qType = 'binary';
    } else if (rawType === 'choice') {
      qType = 'choice';
    } else {
      // Score and unknown primitives are not offered in verdict_mapping (PV9).
      continue;
    }

    const options: string[] = [];
    for (const optList of [rec.options, rec.extra_options]) {
      if (!Array.isArray(optList)) continue;
      for (const opt of optList) {
        if (typeof opt === 'string' && opt.trim() && !options.includes(opt.trim())) {
          options.push(opt.trim());
        } else if (opt && typeof opt === 'object' && !Array.isArray(opt)) {
          const optId = (opt as Record<string, unknown>).id;
          if (typeof optId === 'string' && optId.trim() && !options.includes(optId.trim())) {
            options.push(optId.trim());
          }
        }
      }
    }

    seenIds.add(id);
    questions.push({ id, type: qType, options });
  }

  return { valid: true, boundInstance, questions };
}

/**
 * Updates `binding.instance` inside a System One spec JSON string (or object),
 * preserving all other keys. If the spec is not valid JSON, returns it unchanged.
 */
export function updateSpecBoundInstance(raw: unknown, instance: string | undefined): string {
  const asStr = stringifySystemOneSpec(raw);
  const trimmed = asStr.trim();
  const nextInst = instance?.trim() || undefined;

  if (!trimmed) {
    if (!nextInst) return '';
    return JSON.stringify(
      {
        spec: {
          version: 1,
          binding: { instance: nextInst },
          questions: [
            {
              id: 'q1',
              type: 'binary',
              instructions: 'Evaluate whether this message violates the policy.',
            },
          ],
        },
        inputs: ['message.body'],
      },
      null,
      2
    );
  }

  let parsed: unknown;
  try {
    parsed = JSON.parse(trimmed);
  } catch {
    return asStr;
  }
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
    return asStr;
  }

  const root = { ...(parsed as Record<string, unknown>) };
  const targetIsNested =
    root.spec && typeof root.spec === 'object' && !Array.isArray(root.spec) && !root.questions;

  if (targetIsNested) {
    const specCopy = { ...(root.spec as Record<string, unknown>) };
    const prevBinding =
      specCopy.binding && typeof specCopy.binding === 'object' && !Array.isArray(specCopy.binding)
        ? { ...(specCopy.binding as Record<string, unknown>) }
        : {};
    if (nextInst) {
      prevBinding.instance = nextInst;
      specCopy.binding = prevBinding;
    } else {
      delete prevBinding.instance;
      if (Object.keys(prevBinding).length === 0) {
        delete specCopy.binding;
      } else {
        specCopy.binding = prevBinding;
      }
    }
    root.spec = specCopy;
  } else {
    const prevBinding =
      root.binding && typeof root.binding === 'object' && !Array.isArray(root.binding)
        ? { ...(root.binding as Record<string, unknown>) }
        : {};
    if (nextInst) {
      prevBinding.instance = nextInst;
      root.binding = prevBinding;
    } else {
      delete prevBinding.instance;
      if (Object.keys(prevBinding).length === 0) {
        delete root.binding;
      } else {
        root.binding = prevBinding;
      }
    }
  }

  return JSON.stringify(root, null, 2);
}

/**
 * Computes the four distinct availability states (U0b note):
 * `discovered`, `enabled`, `allowlisted`, and `usable` (`allowlisted && enabled && systemOneEnabled`).
 * A disabled instance is NEVER usable.
 */
export function computeInstanceAvailability(
  instanceName: string,
  availableMeta: SystemOneAvailableInstanceMeta | null | undefined,
  allowlistedNames: readonly string[] | null | undefined,
  systemOneEnabled: boolean
): InstanceAvailabilityState {
  const allowSet = new Set(allowlistedNames ?? []);
  const allowlisted = allowSet.has(instanceName);
  if (availableMeta) {
    const enabled = Boolean(availableMeta.enabled);
    return {
      name: instanceName,
      discovered: true,
      enabled,
      allowlisted,
      usable: allowlisted && enabled && systemOneEnabled,
    };
  }
  return {
    name: instanceName,
    discovered: false,
    enabled: undefined,
    allowlisted,
    usable: false,
  };
}

function completenessSupportsPortable(
  completeness: Record<string, string> | undefined,
  questionType: JudgmentQuestionType | undefined
): boolean {
  if (!completeness) return false;
  const keys =
    questionType === 'binary'
      ? ['binary', 'bool']
      : questionType === 'choice'
        ? ['choice']
        : ['binary', 'bool', 'choice'];
  for (const k of keys) {
    const val = completeness[k];
    if (val === 'complete' || val === 'partial') return true;
  }
  return false;
}

/**
 * Builds the available metric options for a judgment step's `verdict_mapping` (C1/C3):
 * - When A2 discovery succeeded and a bound instance is resolved:
 *   - Portable metrics from `chain_authoring.judgment_mapping.portable_metrics` ONLY
 *     when `distributionCompleteness[questionType]` is `complete` or `partial`.
 *   - Native metrics strictly from the bound instance's `nativeMetrics`.
 * - When A2 discovery succeeded and unbound (pool):
 *   - Portable metrics when every eligible allowlisted+enabled instance supports
 *     `complete`/`partial` distribution for `questionType`.
 *   - Native metrics declared by every eligible instance.
 * - When A2 discovery was unavailable (403/404 non-binder fallback, EM resolution #3):
 *   - Portable metrics from `chain_authoring` only; no native metric speculation
 *     (caller may enter a free-text native metric name, validated by server 400).
 */
export function buildAvailableMetrics(input: {
  questionType?: JudgmentQuestionType | undefined;
  boundInstanceMeta?: SystemOneAvailableInstanceMeta | null | undefined;
  eligibleInstances?: readonly SystemOneAvailableInstanceMeta[] | undefined;
  discoveryAvailable: boolean;
  portableMetrics: readonly PortableMetricDecl[];
}): AvailableMetricOption[] {
  const out: AvailableMetricOption[] = [];
  const seen = new Set<string>();

  const addPortable = (): void => {
    for (const pm of input.portableMetrics) {
      if (seen.has(pm.name)) continue;
      seen.add(pm.name);
      out.push({
        name: pm.name,
        kind: 'portable',
        unit: pm.unit,
        min: pm.min,
        max: pm.max,
        direction: pm.direction,
        undocumented: false,
      });
    }
  };

  const addNative = (nm: NativeMetricDecl): void => {
    if (seen.has(nm.name)) return;
    seen.add(nm.name);
    out.push({
      name: nm.name,
      kind: 'native',
      unit: nm.unit,
      min: nm.min,
      max: nm.max,
      higherMeans: nm.higher_means,
      source: nm.source,
      undocumented: nm.source === 'provider-undocumented',
    });
  };

  if (!input.discoveryAvailable) {
    // Non-binder fallback (EM resolution #3): offer portable metrics from chain_authoring only.
    addPortable();
    return out;
  }

  if (input.boundInstanceMeta) {
    if (
      completenessSupportsPortable(
        input.boundInstanceMeta.distributionCompleteness,
        input.questionType
      )
    ) {
      addPortable();
    }
    for (const nm of input.boundInstanceMeta.nativeMetrics ?? []) {
      addNative(nm);
    }
    return out;
  }

  // Unbound pool with A2 discovery available: intersect across eligible instances.
  const eligible = input.eligibleInstances ?? [];
  if (eligible.length === 0) {
    return out;
  }
  if (
    eligible.every((inst) =>
      completenessSupportsPortable(inst.distributionCompleteness, input.questionType)
    )
  ) {
    addPortable();
  }
  const firstNative = eligible[0]?.nativeMetrics ?? [];
  for (const nm of firstNative) {
    const inAll = eligible.every((inst) =>
      (inst.nativeMetrics ?? []).some((cand) => cand.name === nm.name)
    );
    if (inAll) {
      addNative(nm);
    }
  }
  return out;
}

/**
 * Computes C1 interval overlap between `verdict_mapping` (`op`, `threshold`) and
 * optional `floor` (`metric`, `op`, `value`) within `[domainMin, domainMax]`.
 *
 * Mirrors `metricIntervalsOverlap` in `pkg/messagepolicy/validate_judgment.go:446`:
 * - Same metric: returns the effective intersection range and `empty: true` ONLY
 *   when no value satisfies both constraints (e.g. `floor >= 0.9` with `verdict >= 0.8`
 *   has intersection `[0.9, 1]` and is VALID).
 * - Cross-metric: no static check; returns `empty: false` with both conditions shown.
 */
export function computeMetricOverlap(input: {
  metric: string;
  op: VerdictMappingOp;
  threshold: number;
  floor?: MessagePolicyMetricFloor | undefined;
  domainMin?: number | undefined;
  domainMax?: number | undefined;
}): MetricOverlapResult {
  if (!input.floor || !input.floor.metric) {
    return { kind: 'no_floor', empty: false, rangeLabel: '' };
  }

  if (input.floor.metric !== input.metric) {
    return {
      kind: 'cross_metric',
      empty: false,
      rangeLabel: `Floor: ${input.floor.metric} ${input.floor.op} ${input.floor.value} AND Verdict: ${input.metric} ${input.op} ${input.threshold}`,
    };
  }

  let lo =
    typeof input.domainMin === 'number' && Number.isFinite(input.domainMin)
      ? input.domainMin
      : -Infinity;
  let loInc = Number.isFinite(lo);
  let hi =
    typeof input.domainMax === 'number' && Number.isFinite(input.domainMax)
      ? input.domainMax
      : Infinity;
  let hiInc = Number.isFinite(hi);

  const apply = (op: VerdictMappingOp, v: number): void => {
    if (!Number.isFinite(v)) return;
    switch (op) {
      case '>=':
        if (v > lo) {
          lo = v;
          loInc = true;
        }
        break;
      case '>':
        if (v > lo || (v === lo && loInc)) {
          lo = v;
          loInc = false;
        }
        break;
      case '<=':
        if (v < hi) {
          hi = v;
          hiInc = true;
        }
        break;
      case '<':
        if (v < hi || (v === hi && hiInc)) {
          hi = v;
          hiInc = false;
        }
        break;
    }
  };

  apply(input.op, input.threshold);
  apply(input.floor.op, input.floor.value);

  const empty = lo > hi || (lo === hi && !(loInc && hiInc));
  if (empty) {
    return {
      kind: 'same_metric',
      empty: true,
      rangeLabel: 'Empty range (floor and threshold cannot both hold)',
    };
  }

  const leftBracket = loInc ? '[' : '(';
  const rightBracket = hiInc ? ']' : ')';
  const leftVal = Number.isFinite(lo) ? String(lo) : '-∞';
  const rightVal = Number.isFinite(hi) ? String(hi) : '+∞';
  return {
    kind: 'same_metric',
    empty: false,
    rangeLabel: `${input.metric} ∈ ${leftBracket}${leftVal}, ${rightVal}${rightBracket}`,
  };
}

@customElement('scion-judgment-verdict-controls')
export class ScionJudgmentVerdictControls extends LitElement {
  @property({ type: Object })
  value?: MessagePolicyVerdictMapping | undefined;

  @property({ type: Array })
  questions: readonly ParsedSpecQuestion[] = [];

  @property({ type: Object })
  judgmentMapping: ChainAuthoringJudgmentMapping = EMPTY_JUDGMENT_MAPPING;

  @property({ type: String })
  boundInstanceName = '';

  @property({ type: Object })
  boundInstanceMeta: SystemOneAvailableInstanceMeta | null = null;

  @property({ type: Array })
  eligibleInstances: readonly SystemOneAvailableInstanceMeta[] = [];

  @property({ type: Array })
  allowlistedNames: readonly string[] = [];

  @property({ type: Boolean })
  discoveryAvailable = false;

  @property({ type: Boolean })
  systemOneEnabled = false;

  @property({ type: Boolean })
  readonly = false;

  /**
   * Field-level errors mapped from server `invalid_verdict_mapping` sub-paths
   * (e.g. `question`, `answer_match`, `metric`, `op`, `threshold`, `verdict`,
   * `floor`, `floor.metric`, `floor.op`, `floor.value`, or `""` for root).
   */
  @property({ type: Object })
  fieldErrors: Record<string, string> = {};

  @state() private customMetricMode = false;
  @state() private customFloorMetricMode = false;

  static override styles = css`
    :host {
      display: block;
    }

    .vm-wrap {
      display: flex;
      flex-direction: column;
      gap: 0.625rem;
      padding: 0.625rem 0.75rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
    }

    .vm-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .vm-title {
      font-size: 0.8125rem;
      font-weight: 600;
      color: var(--scion-text);
    }

    .badge-row {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      flex-wrap: wrap;
    }

    .vm-grid {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(150px, 1fr));
      gap: 0.5rem;
      align-items: start;
    }

    .floor-box {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
      padding-top: 0.5rem;
      border-top: 1px dashed var(--scion-border);
    }

    .meta-note {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      margin: 0;
      display: flex;
      align-items: center;
      gap: 0.375rem;
      flex-wrap: wrap;
    }

    .field-error {
      font-size: 0.75rem;
      color: var(--sl-color-danger-700);
      background: var(--sl-color-danger-50);
      border: 1px solid var(--sl-color-danger-200);
      border-radius: var(--scion-radius-sm);
      padding: 0.25rem 0.5rem;
    }

    .overlap-ok {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      font-family: var(--scion-font-mono);
    }

    .mono {
      font-family: var(--scion-font-mono);
    }
  `;

  private emitChange(next: MessagePolicyVerdictMapping | undefined): void {
    this.dispatchEvent(
      new CustomEvent<{ value: MessagePolicyVerdictMapping | undefined }>(
        'verdict-mapping-changed',
        {
          detail: { value: next },
          bubbles: true,
          composed: true,
        }
      )
    );
  }

  private get ops(): readonly VerdictMappingOp[] {
    return this.judgmentMapping.ops.length > 0 ? this.judgmentMapping.ops : DEFAULT_OPS;
  }

  private get verdicts(): readonly VerdictMappingVerdict[] {
    return this.judgmentMapping.verdicts.length > 0
      ? this.judgmentMapping.verdicts
      : DEFAULT_VERDICTS;
  }

  private get selectedQuestion(): ParsedSpecQuestion | undefined {
    const qId = this.value?.question;
    if (!qId) return undefined;
    return this.questions.find((q) => q.id === qId);
  }

  private get availableMetrics(): AvailableMetricOption[] {
    return buildAvailableMetrics({
      questionType: this.selectedQuestion?.type,
      boundInstanceMeta: this.boundInstanceMeta,
      eligibleInstances: this.eligibleInstances,
      discoveryAvailable: this.discoveryAvailable,
      portableMetrics: this.judgmentMapping.portable_metrics,
    });
  }

  private createDefaultMapping(): MessagePolicyVerdictMapping {
    const firstQ = this.questions[0];
    const metrics = buildAvailableMetrics({
      questionType: firstQ?.type,
      boundInstanceMeta: this.boundInstanceMeta,
      eligibleInstances: this.eligibleInstances,
      discoveryAvailable: this.discoveryAvailable,
      portableMetrics: this.judgmentMapping.portable_metrics,
    });
    const firstMetric = metrics[0]?.name ?? 'p_top';
    const answerMatch =
      firstQ?.type === 'choice'
        ? { choice: firstQ.options[0] ?? '' }
        : firstQ?.type === 'binary'
          ? { bool: true }
          : undefined;
    return {
      question: firstQ?.id ?? '',
      ...(answerMatch ? { answer_match: answerMatch } : {}),
      metric: firstMetric,
      op: this.ops.includes('>=') ? '>=' : (this.ops[0] ?? '>='),
      threshold: 0.8,
      verdict: this.verdicts.includes('reject') ? 'reject' : (this.verdicts[0] ?? 'reject'),
    };
  }

  private patchMapping(patch: Partial<MessagePolicyVerdictMapping>): void {
    if (!this.value) return;
    this.emitChange({ ...this.value, ...patch });
  }

  private renderFieldError(key: string): TemplateResult | typeof nothing {
    const msg = this.fieldErrors[key];
    if (!msg) return nothing;
    return html`<div class="field-error" role="alert" data-vm-error=${key}>${msg}</div>`;
  }

  private renderAvailabilityBadges(): TemplateResult | typeof nothing {
    const name = this.boundInstanceName.trim();
    if (!name) return nothing;
    const avail = computeInstanceAvailability(
      name,
      this.boundInstanceMeta,
      this.allowlistedNames,
      this.systemOneEnabled
    );
    return html`
      <div class="badge-row" data-instance-availability-badges>
        <span class="meta-note">Instance <span class="mono">${avail.name}</span>:</span>
        <sl-badge variant=${avail.discovered ? 'primary' : 'neutral'} data-avail-badge="discovered">
          ${avail.discovered ? 'discovered' : 'not discovered'}
        </sl-badge>
        ${avail.discovered
          ? html`
              <sl-badge variant=${avail.enabled ? 'success' : 'danger'} data-avail-badge="enabled">
                ${avail.enabled ? 'enabled' : 'disabled'}
              </sl-badge>
            `
          : nothing}
        <sl-badge
          variant=${avail.allowlisted ? 'primary' : 'warning'}
          data-avail-badge="allowlisted"
        >
          ${avail.allowlisted ? 'allowlisted' : 'not allowlisted'}
        </sl-badge>
        <sl-badge variant=${avail.usable ? 'success' : 'neutral'} data-avail-badge="usable">
          ${avail.usable ? 'usable' : 'not usable'}
        </sl-badge>
      </div>
    `;
  }

  private renderMetricMeta(
    metricName: string,
    metrics: readonly AvailableMetricOption[]
  ): TemplateResult | typeof nothing {
    const decl = metrics.find((m) => m.name === metricName);
    if (!decl) return nothing;
    return html`
      <div class="meta-note" data-metric-meta=${decl.name}>
        <span
          >Range: <span class="mono">[${decl.min}, ${decl.max}]</span>${decl.unit
            ? ` (${decl.unit})`
            : ''}</span
        >
        ${decl.direction
          ? html`
              <sl-badge variant="neutral" data-metric-direction=${decl.direction}>
                ${decl.direction === 'lower_stronger' ? 'stronger = lower' : 'stronger = higher'}
              </sl-badge>
            `
          : nothing}
        ${decl.higherMeans
          ? html`<span data-metric-higher-means>Higher means: ${decl.higherMeans}</span>`
          : nothing}
        ${decl.undocumented
          ? html`
              <sl-badge variant="warning" data-undocumented-source-badge>
                provider-undocumented
              </sl-badge>
            `
          : nothing}
      </div>
    `;
  }

  override render(): TemplateResult {
    const vm = this.value;
    const metrics = this.availableMetrics;
    const selectedMetric = vm ? metrics.find((m) => m.name === vm.metric) : undefined;
    const isCustomMetric =
      !this.discoveryAvailable &&
      Boolean(vm?.metric) &&
      !metrics.some((m) => m.name === vm?.metric);
    const showCustomMetricInput =
      !this.discoveryAvailable && (this.customMetricMode || isCustomMetric);

    const floor = vm?.floor;
    const isCustomFloorMetric =
      !this.discoveryAvailable &&
      Boolean(floor?.metric) &&
      !metrics.some((m) => m.name === floor?.metric);
    const showCustomFloorInput =
      !this.discoveryAvailable && (this.customFloorMetricMode || isCustomFloorMetric);

    const overlap = vm
      ? computeMetricOverlap({
          metric: vm.metric,
          op: vm.op,
          threshold: vm.threshold,
          floor: vm.floor,
          domainMin: selectedMetric?.min,
          domainMax: selectedMetric?.max,
        })
      : null;

    const q = this.selectedQuestion;
    const questionMissingFromSpec = Boolean(vm?.question) && !q;

    return html`
      <div class="vm-wrap" data-judgment-verdict-controls>
        ${this.renderAvailabilityBadges()}

        <div class="vm-header">
          <div style="display: inline-flex; align-items: center; gap: 0.25rem;">
            <span class="vm-title">Direct verdict mapping (optional)</span>
            <sl-tooltip hoist data-vm-info-tooltip>
              <div slot="content" data-vm-info-content style="text-align: left;">
                Without a verdict mapping, this judgment step enriches downstream CEL steps via
                <code>chain.&lt;step_id&gt;</code>.
              </div>
              <sl-icon-button
                name="info-circle"
                label="About direct verdict mapping"
                data-vm-info-btn
              ></sl-icon-button>
            </sl-tooltip>
          </div>
          ${!this.readonly
            ? html`
                <sl-checkbox
                  ?checked=${Boolean(vm)}
                  data-vm-enable-toggle
                  @sl-change=${(e: Event) => {
                    const checked = (e.target as HTMLInputElement).checked;
                    this.emitChange(checked ? this.createDefaultMapping() : undefined);
                  }}
                >
                  Emit direct verdict from judgment metric
                </sl-checkbox>
              `
            : nothing}
        </div>

        ${this.renderFieldError('')}
        ${!vm
          ? nothing
          : html`
              <div class="vm-grid">
                <div>
                  <sl-select
                    size="small"
                    label="Question"
                    hoist
                    ?disabled=${this.readonly}
                    .value=${vm.question}
                    data-vm-question
                    @sl-change=${(e: Event) => {
                      const nextQId = (e.target as HTMLSelectElement).value;
                      const nextQ = this.questions.find((item) => item.id === nextQId);
                      const nextAnswerMatch =
                        nextQ?.type === 'choice'
                          ? { choice: nextQ.options[0] ?? '' }
                          : nextQ?.type === 'binary'
                            ? { bool: true }
                            : vm.answer_match;
                      this.patchMapping({
                        question: nextQId,
                        answer_match: nextAnswerMatch,
                      });
                    }}
                  >
                    ${questionMissingFromSpec
                      ? html`<sl-option value=${vm.question}>${vm.question}</sl-option>`
                      : nothing}
                    ${this.questions.map(
                      (item) =>
                        html`<sl-option value=${item.id}>${item.id} (${item.type})</sl-option>`
                    )}
                  </sl-select>
                  ${this.renderFieldError('question')}
                </div>

                <div>
                  ${q?.type === 'choice'
                    ? html`
                        <sl-select
                          size="small"
                          label="Answer match (choice)"
                          hoist
                          ?disabled=${this.readonly}
                          .value=${vm.answer_match?.choice ?? ''}
                          data-vm-answer-choice
                          @sl-change=${(e: Event) => {
                            const choice = (e.target as HTMLSelectElement).value;
                            this.patchMapping({ answer_match: { choice } });
                          }}
                        >
                          ${vm.answer_match?.choice && !q.options.includes(vm.answer_match.choice)
                            ? html`<sl-option value=${vm.answer_match.choice}
                                >${vm.answer_match.choice}</sl-option
                              >`
                            : nothing}
                          ${q.options.map(
                            (opt) => html`<sl-option value=${opt}>${opt}</sl-option>`
                          )}
                        </sl-select>
                      `
                    : html`
                        <sl-select
                          size="small"
                          label="Answer match (bool)"
                          hoist
                          ?disabled=${this.readonly}
                          .value=${vm.answer_match?.bool === false ? 'false' : 'true'}
                          data-vm-answer-bool
                          @sl-change=${(e: Event) => {
                            const raw = (e.target as HTMLSelectElement).value;
                            this.patchMapping({ answer_match: { bool: raw === 'true' } });
                          }}
                        >
                          <sl-option value="true">true</sl-option>
                          <sl-option value="false">false</sl-option>
                        </sl-select>
                      `}
                  ${this.renderFieldError('answer_match')}
                </div>

                <div>
                  <sl-select
                    size="small"
                    label="Metric"
                    hoist
                    ?disabled=${this.readonly}
                    .value=${showCustomMetricInput ? CUSTOM_METRIC_SENTINEL : vm.metric}
                    data-vm-metric
                    @sl-change=${(e: Event) => {
                      const val = (e.target as HTMLSelectElement).value;
                      if (val === CUSTOM_METRIC_SENTINEL) {
                        this.customMetricMode = true;
                        this.patchMapping({ metric: '' });
                      } else {
                        this.customMetricMode = false;
                        this.patchMapping({ metric: val });
                      }
                    }}
                  >
                    ${!showCustomMetricInput &&
                    vm.metric &&
                    !metrics.some((m) => m.name === vm.metric)
                      ? html`<sl-option value=${vm.metric}>${vm.metric}</sl-option>`
                      : nothing}
                    ${metrics.map(
                      (m) =>
                        html`<sl-option value=${m.name} data-metric-option=${m.name}>
                          ${m.name} (${m.kind})
                        </sl-option>`
                    )}
                    ${!this.discoveryAvailable
                      ? html`<sl-option value=${CUSTOM_METRIC_SENTINEL}>
                          Custom native metric…
                        </sl-option>`
                      : nothing}
                  </sl-select>
                  ${showCustomMetricInput
                    ? html`
                        <sl-input
                          size="small"
                          label="Native metric name"
                          placeholder="e.g. provider.confidence"
                          ?disabled=${this.readonly}
                          .value=${vm.metric}
                          data-vm-metric-custom
                          @sl-input=${(e: Event) => {
                            this.patchMapping({
                              metric: (e.target as HTMLInputElement).value.trim(),
                            });
                          }}
                        ></sl-input>
                      `
                    : nothing}
                  ${this.renderFieldError('metric')}
                </div>

                <div>
                  <sl-select
                    size="small"
                    label="Operator"
                    hoist
                    ?disabled=${this.readonly}
                    .value=${vm.op}
                    data-vm-op
                    @sl-change=${(e: Event) => {
                      this.patchMapping({
                        op: (e.target as HTMLSelectElement).value as VerdictMappingOp,
                      });
                    }}
                  >
                    ${this.ops.map((op) => html`<sl-option value=${op}>${op}</sl-option>`)}
                  </sl-select>
                  ${this.renderFieldError('op')}
                </div>

                <div>
                  <sl-input
                    size="small"
                    type="number"
                    step="any"
                    label="Threshold"
                    ?disabled=${this.readonly}
                    .min=${selectedMetric ? String(selectedMetric.min) : ''}
                    .max=${selectedMetric ? String(selectedMetric.max) : ''}
                    .value=${String(vm.threshold)}
                    data-vm-threshold
                    @sl-input=${(e: Event) => {
                      const n = Number.parseFloat((e.target as HTMLInputElement).value);
                      if (Number.isFinite(n)) {
                        this.patchMapping({ threshold: n });
                      }
                    }}
                  ></sl-input>
                  ${this.renderFieldError('threshold')}
                </div>

                <div>
                  <sl-select
                    size="small"
                    label="Verdict"
                    hoist
                    ?disabled=${this.readonly}
                    .value=${vm.verdict}
                    data-vm-verdict
                    @sl-change=${(e: Event) => {
                      this.patchMapping({
                        verdict: (e.target as HTMLSelectElement).value as VerdictMappingVerdict,
                      });
                    }}
                  >
                    ${this.verdicts.map((v) => html`<sl-option value=${v}>${v}</sl-option>`)}
                  </sl-select>
                  ${this.renderFieldError('verdict')}
                </div>
              </div>

              ${this.renderMetricMeta(vm.metric, metrics)}

              <div class="floor-box">
                <div class="vm-header">
                  <span class="vm-title">Optional metric floor</span>
                  ${!this.readonly
                    ? html`
                        <sl-checkbox
                          ?checked=${Boolean(floor)}
                          data-vm-floor-toggle
                          @sl-change=${(e: Event) => {
                            const checked = (e.target as HTMLInputElement).checked;
                            this.patchMapping({
                              floor: checked
                                ? {
                                    metric: vm.metric || metrics[0]?.name || 'p_top',
                                    op: '>=',
                                    value: 0.5,
                                  }
                                : undefined,
                            });
                          }}
                        >
                          Require minimum floor
                        </sl-checkbox>
                      `
                    : nothing}
                </div>

                ${this.renderFieldError('floor')}
                ${floor
                  ? html`
                      <div class="vm-grid">
                        <div>
                          <sl-select
                            size="small"
                            label="Floor metric"
                            hoist
                            ?disabled=${this.readonly}
                            .value=${showCustomFloorInput ? CUSTOM_METRIC_SENTINEL : floor.metric}
                            data-vm-floor-metric
                            @sl-change=${(e: Event) => {
                              const val = (e.target as HTMLSelectElement).value;
                              if (val === CUSTOM_METRIC_SENTINEL) {
                                this.customFloorMetricMode = true;
                                this.patchMapping({ floor: { ...floor, metric: '' } });
                              } else {
                                this.customFloorMetricMode = false;
                                this.patchMapping({ floor: { ...floor, metric: val } });
                              }
                            }}
                          >
                            ${!showCustomFloorInput &&
                            floor.metric &&
                            !metrics.some((m) => m.name === floor.metric)
                              ? html`<sl-option value=${floor.metric}>${floor.metric}</sl-option>`
                              : nothing}
                            ${metrics.map(
                              (m) =>
                                html`<sl-option value=${m.name}>${m.name} (${m.kind})</sl-option>`
                            )}
                            ${!this.discoveryAvailable
                              ? html`<sl-option value=${CUSTOM_METRIC_SENTINEL}>
                                  Custom native metric…
                                </sl-option>`
                              : nothing}
                          </sl-select>
                          ${showCustomFloorInput
                            ? html`
                                <sl-input
                                  size="small"
                                  label="Floor native metric"
                                  ?disabled=${this.readonly}
                                  .value=${floor.metric}
                                  data-vm-floor-metric-custom
                                  @sl-input=${(e: Event) => {
                                    this.patchMapping({
                                      floor: {
                                        ...floor,
                                        metric: (e.target as HTMLInputElement).value.trim(),
                                      },
                                    });
                                  }}
                                ></sl-input>
                              `
                            : nothing}
                          ${this.renderFieldError('floor.metric')}
                        </div>

                        <div>
                          <sl-select
                            size="small"
                            label="Floor operator"
                            hoist
                            ?disabled=${this.readonly}
                            .value=${floor.op}
                            data-vm-floor-op
                            @sl-change=${(e: Event) => {
                              this.patchMapping({
                                floor: {
                                  ...floor,
                                  op: (e.target as HTMLSelectElement).value as VerdictMappingOp,
                                },
                              });
                            }}
                          >
                            ${this.ops.map((op) => html`<sl-option value=${op}>${op}</sl-option>`)}
                          </sl-select>
                          ${this.renderFieldError('floor.op')}
                        </div>

                        <div>
                          <sl-input
                            size="small"
                            type="number"
                            step="any"
                            label="Floor value"
                            ?disabled=${this.readonly}
                            .value=${String(floor.value)}
                            data-vm-floor-value
                            @sl-input=${(e: Event) => {
                              const n = Number.parseFloat((e.target as HTMLInputElement).value);
                              if (Number.isFinite(n)) {
                                this.patchMapping({ floor: { ...floor, value: n } });
                              }
                            }}
                          ></sl-input>
                          ${this.renderFieldError('floor.value')}
                        </div>
                      </div>

                      ${overlap && overlap.kind !== 'no_floor'
                        ? overlap.empty
                          ? html`
                              <div class="field-error" role="alert" data-overlap-empty-error>
                                ${overlap.rangeLabel}
                              </div>
                            `
                          : html`
                              <div class="overlap-ok" data-overlap-summary>
                                Effective range: ${overlap.rangeLabel}
                              </div>
                            `
                        : nothing}
                    `
                  : nothing}
              </div>

              <p class="meta-note" data-missing-results-note>
                <sl-icon name="info-circle"></sl-icon>
                <span>
                  Metric unavailable, not applicable, or below floor → policy
                  <span class="mono">on_uncertain</span> handling.
                </span>
              </p>
            `}
      </div>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-judgment-verdict-controls': ScionJudgmentVerdictControls;
  }
}
