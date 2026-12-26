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
 * Create / edit form for Message Policies (R-A single-format ordered steps editor).
 *
 * - Reuses shared Base A `<scion-step-list-editor>` for ordered steps (`steps[]`).
 * - Single authoring format: every new policy authors ordered steps (a single CEL
 *   rule is a one-step `violation` chain).
 * - Admission-aware: surfaces, modes, roles, and dialects come strictly from
 *   `chainCapabilities` (never inferred from `hub.message_policy_chains`).
 * - When `chainCapabilities.enabled` is false (or absent), renders an unavailable
 *   state with no legacy fallback.
 * - Supports "Replace with steps" for legacy-format rows: opens with EMPTY steps
 *   (no prefill from legacy rules) and saves as a full-`steps` PATCH with required
 *   `expected_revision` under the usual confirmations.
 * - Sends `expected_revision` on every PATCH and handles `409 revision_conflict`
 *   with a conflict banner + reload button.
 * - Maps `400 invalid_rule` line/column and P3 `422 details.step/role` to the
 *   exact step row.
 * - Validates on Save only (no debounced `/test` calls while typing).
 */

import { LitElement, html, css, nothing, type TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { DialogKeyboardController, keyboardSafeDialogStyles } from '../shared/dialog-keyboard.js';

import { apiFetch } from '../../client/api.js';
import '../shared/step-list-editor.js';
import '../shared/system-one/index.js';
import './judgment-verdict-controls.js';
import type {
  StepBodyRenderContext,
  StepDialectAdmission,
  StepDialectRenderers,
  StepListStep,
  StepRoleBadge,
  StepRowError,
  StepRowSlotRenderers,
} from '../shared/step-list-editor.js';
import type { SystemOneSpecError } from '../shared/system-one/index.js';
import {
  DISABLED_CHAIN_CAPABILITIES,
  EMPTY_JUDGMENT_MAPPING,
  hasJudgmentStepAdmission,
  sanitizeChainAuthoringCapabilities,
  type ChainAuthoringCapabilities,
} from './capabilities.js';
import {
  computeMetricOverlap,
  parseJudgmentSpec,
  stringifySystemOneSpec,
  updateSpecBoundInstance,
} from './judgment-verdict-controls.js';
import {
  KNOWN_CEL_FAILURE_REASONS,
  KNOWN_SYSTEM_ONE_FAILURE_REASONS,
  formatSurfaceLabel,
  getPolicyStepsView,
  isLegacyFormatPolicy,
  parsePolicyApiError,
  type CoverageInfo,
  type CreateMessagePolicyRequest,
  type MessagePolicy,
  type MessagePolicyInlineSpec,
  type MessagePolicyMode,
  type MessagePolicyOutcome,
  type MessagePolicyPreset,
  type MessagePolicyScope,
  type MessagePolicyStep,
  type MessagePolicyStepRole,
  type MessagePolicyVerdictMapping,
  type PatchMessagePolicyRequest,
  type ProjectAgentSummary,
  type StructuredPolicyError,
  type SystemOneAvailableInstanceMeta,
} from './types.js';

interface FailedReasonOverride {
  reason: string;
  outcome: MessagePolicyOutcome;
}

interface PendingSaveConfirm {
  modeChanged: boolean;
  enabledChanged: boolean;
  fromMode: string;
  toMode: MessagePolicyMode;
  fromEnabled: boolean;
  toEnabled: boolean;
  replacingLegacy: boolean;
}

function stringArraysEqual(
  a: readonly string[] | undefined,
  b: readonly string[] | undefined
): boolean {
  const aa = a ?? [];
  const bb = b ?? [];
  if (aa.length !== bb.length) return false;
  return aa.every((v, i) => v === bb[i]);
}

const AGENT_RECIPIENT_SURFACES = new Set(['agent_dm', 'mention_delivery']);

const SURFACE_IMPLIED_RECIPIENT_KIND: Readonly<Record<string, string>> = {
  agent_to_user: 'user',
  agent_to_conversation: 'conversation',
  agent_dm: 'agent',
  mention_delivery: 'agent',
};

export function hasAgentRecipientSurface(surfaces: readonly string[]): boolean {
  return surfaces.some((s) => AGENT_RECIPIENT_SURFACES.has(s));
}

/**
 * Projects effective surfaces from a stored scope when legacy `scope.recipient.kinds`
 * is non-empty, mirroring the server's `surfaceRecipientKind` mapping (E1).
 * Once the server returns effective surfaces and omits `kinds`, this is a no-op.
 */
export function projectEffectiveSurfaces(scope: MessagePolicyScope | undefined): string[] {
  const surfaces = scope?.surfaces ?? [];
  const kinds = scope?.recipient?.kinds;
  if (!kinds || kinds.length === 0) {
    return [...surfaces];
  }
  const kindSet = new Set(kinds);
  return surfaces.filter((s) => {
    const implied = SURFACE_IMPLIED_RECIPIENT_KIND[s];
    return implied === undefined || kindSet.has(implied);
  });
}

function scopesEqual(a: MessagePolicyScope, b: MessagePolicyScope): boolean {
  if (!stringArraysEqual(projectEffectiveSurfaces(a), projectEffectiveSurfaces(b))) return false;
  const aAll = Boolean(a.sender?.all_agents || !a.sender?.agent_ids?.length);
  const bAll = Boolean(b.sender?.all_agents || !b.sender?.agent_ids?.length);
  if (aAll !== bAll) return false;
  if (!aAll && !stringArraysEqual(a.sender?.agent_ids, b.sender?.agent_ids)) return false;
  if (!stringArraysEqual(a.recipient?.agent_ids, b.recipient?.agent_ids)) return false;
  return true;
}

/**
 * Valid minimal System One Envelope scaffold for newly added judgment steps (R3).
 * Uses only strict `pkg/systemone/spec` `Envelope`/`Spec`/`Question` fields
 * (`instructions`, never `prompt`) so it passes `s1spec.Compile` with `DisallowUnknownFields`.
 */
export const DEFAULT_JUDGMENT_SPEC = Object.freeze({
  spec: Object.freeze({
    version: 1,
    questions: Object.freeze([
      Object.freeze({
        id: 'q1',
        type: 'binary',
        instructions: 'Evaluate whether this message violates the policy.',
      }),
    ]),
  }),
  inputs: Object.freeze(['message.body']),
});

export const STEP_ID_PATTERN = /^[a-z][a-z0-9_]{0,31}$/;

const AUTO_STEP_ID_PATTERN = /^(violation|guard|judgment)(_\d+)?$/;

export function validateStepId(id: string): string | null {
  if (!id || !id.trim()) {
    return 'Step ID is required (1–32 lowercase letters, digits, or underscores; start with a letter).';
  }
  if (!STEP_ID_PATTERN.test(id)) {
    return 'Use 1–32 lowercase letters, digits, or underscores, starting with a letter (used as chain.<step_id>).';
  }
  return null;
}

export function nextAutoStepId(
  role: 'guard' | 'violation' | 'judgment',
  existingSteps: readonly MessagePolicyStep[],
  excludeIndex?: number
): string {
  const used = new Set<string>();
  existingSteps.forEach((s, i) => {
    if (i !== excludeIndex && s.id) used.add(s.id);
  });
  let n = 1;
  let candidate = `${role}_${n}`;
  while (used.has(candidate)) {
    n += 1;
    candidate = `${role}_${n}`;
  }
  return candidate;
}

export function buildStepForRoleSwitch(
  step: MessagePolicyStep,
  nextRole: MessagePolicyStepRole,
  existingSteps: readonly MessagePolicyStep[],
  index: number
): MessagePolicyStep {
  const nextId =
    !step.id || AUTO_STEP_ID_PATTERN.test(step.id)
      ? nextAutoStepId(nextRole, existingSteps, index)
      : step.id;

  if (nextRole === 'judgment') {
    const next: MessagePolicyStep = {
      ...step,
      id: nextId,
      role: 'judgment',
      dialect: 'system_one',
      system_one: step.system_one ?? JSON.stringify(DEFAULT_JUDGMENT_SPEC, null, 2),
    };
    delete next.expr;
    return next;
  }

  const next: MessagePolicyStep = {
    ...step,
    id: nextId,
    role: nextRole,
    dialect: 'cel',
    expr: step.expr ?? '',
  };
  delete next.system_one;
  delete next.verdict_mapping;
  return next;
}

export interface ReconcileChainStepOptions {
  /** When true, dialect edits on valid rows sync the paired role (F3) instead of rejecting. */
  syncRoleOnDialectChange?: boolean;
  /** Whether System One judgment authoring is currently admitted (hub + flag). */
  canAuthorJudgment?: boolean;
  /** Valid CEL role to assign when switching explicitly from system_one -> cel. */
  defaultCelRole?: 'guard' | 'violation';
}

function isValidRoleDialectPair(role: string, dialect: string): boolean {
  if (role === 'judgment') return dialect === 'system_one';
  if (role === 'guard' || role === 'violation') return dialect === 'cel';
  return false;
}

/**
 * Pure helper enforcing R1/F3 role-dialect pinning and judgment cap on Base A
 * `steps-changed` emissions:
 * - Keys reconciliation by same-slot positional match when lengths & IDs agree,
 *   falling back to unique `step.id` only so moves, deletes, and duplicate IDs
 *   never duplicate or drop steps.
 * - When `syncRoleOnDialectChange` is enabled (F3), switching Dialect on a valid
 *   row updates the paired Role in lockstep (`cel` ↔ `violation`/`guard`,
 *   `system_one` ↔ `judgment` with default spec) subject to `canAuthorJudgment`
 *   and `maxJudgmentSteps`. Otherwise rejects mismatched pairs by restoring `prev`.
 */
export function reconcileChainStepChanges(
  prevSteps: readonly MessagePolicyStep[],
  nextSteps: readonly MessagePolicyStep[],
  maxJudgmentSteps: number,
  opts?: ReconcileChainStepOptions
): MessagePolicyStep[] {
  const prevById = new Map<string, MessagePolicyStep>();
  const idCount = new Map<string, number>();
  for (const s of prevSteps) {
    if (s.id) {
      idCount.set(s.id, (idCount.get(s.id) ?? 0) + 1);
      prevById.set(s.id, s);
    }
  }

  const syncRole = Boolean(opts?.syncRoleOnDialectChange);
  const canAuthorJudgment = Boolean(opts?.canAuthorJudgment);
  const sameLength = nextSteps.length === prevSteps.length;
  const reconciled = nextSteps.map((st, idx) => {
    if (isValidRoleDialectPair(st.role, st.dialect)) {
      return st;
    }
    const sameSlot = sameLength ? prevSteps[idx] : undefined;
    const prev =
      sameSlot && sameSlot.id === st.id
        ? sameSlot
        : st.id && idCount.get(st.id) === 1
          ? prevById.get(st.id)
          : undefined;
    if (prev && isValidRoleDialectPair(prev.role, prev.dialect)) {
      if (syncRole) {
        if (st.dialect === 'system_one' && prev.dialect === 'cel') {
          if (canAuthorJudgment) {
            return buildStepForRoleSwitch(prev, 'judgment', prevSteps, idx);
          }
          return prev;
        }
        if (st.dialect === 'cel' && prev.dialect === 'system_one') {
          return buildStepForRoleSwitch(prev, opts?.defaultCelRole ?? 'violation', prevSteps, idx);
        }
      }
      return prev;
    }
    return st;
  });

  const prevJudgmentCount = prevSteps.filter(
    (s) => s.role === 'judgment' || s.dialect === 'system_one'
  ).length;
  const nextJudgmentCount = reconciled.filter(
    (s) => s.role === 'judgment' || s.dialect === 'system_one'
  ).length;
  if (nextJudgmentCount > prevJudgmentCount && nextJudgmentCount > maxJudgmentSteps) {
    return [...prevSteps];
  }

  return reconciled;
}

const CEL_ROLE_TOOLTIP_MAP: Readonly<Record<'violation' | 'guard', string>> = {
  violation: '- Violation: true → reject message',
  guard: '- Guard: false → skip this policy (does not reject)',
};

const SYSTEM_ONE_ROLE_TOOLTIP_MAP: Readonly<Record<'judgment', string>> = {
  judgment: '- Judgment: Evaluates a System One spec (validated on Save only).',
};

const CHAIN_ROLE_BADGES: Record<string, StepRoleBadge> = {
  guard: { label: 'GUARD', variant: 'primary' },
  violation: { label: 'VIOLATION', variant: 'danger' },
  judgment: { label: 'JUDGMENT', variant: 'warning' },
};

const CEL_FIELDS_REFERENCE: ReadonlyArray<{ field: string; desc: string }> = [
  { field: 'message.body', desc: 'Message text (string, truncated at 16 KiB)' },
  { field: 'message.type', desc: 'Message type (e.g. "message")' },
  { field: 'message.has_choices', desc: 'Whether structured choices are attached (bool)' },
  { field: 'message.urgent', desc: 'Whether the message is marked urgent (bool)' },
  { field: 'message.attachment_count', desc: 'Number of attachments (int)' },
  { field: 'surface', desc: 'Current surface (e.g. "agent_to_user")' },
  { field: 'sender.id / sender.slug', desc: 'Sending agent ID and slug' },
  {
    field: 'recipient.kind / recipient.id',
    desc: 'Recipient kind ("user" | "conversation" | "agent") and ID',
  },
  { field: 'conversation.kind', desc: 'Conversation kind ("direct" | "group")' },
];

function serializeStepForWire(s: MessagePolicyStep): MessagePolicyStep {
  const {
    id,
    role,
    dialect,
    expr,
    system_one,
    reason,
    remediation,
    verdict_mapping,
    readonly: _uiReadonly,
    ...extraFields
  } = s;

  let wireSystemOne: unknown = system_one;
  if (dialect === 'system_one' && typeof system_one === 'string') {
    const trimmed = system_one.trim();
    if (trimmed) {
      try {
        const parsed: unknown = JSON.parse(trimmed);
        if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
          wireSystemOne = parsed;
        }
      } catch {
        // Keep raw string so server returns structured 400 validation error.
        wireSystemOne = system_one;
      }
    }
  }

  let wireVerdictMapping: MessagePolicyVerdictMapping | undefined;
  if (verdict_mapping && typeof verdict_mapping === 'object') {
    wireVerdictMapping = {
      question: verdict_mapping.question,
      ...(verdict_mapping.answer_match ? { answer_match: verdict_mapping.answer_match } : {}),
      metric: verdict_mapping.metric,
      op: verdict_mapping.op,
      threshold: verdict_mapping.threshold,
      verdict: verdict_mapping.verdict,
      ...(verdict_mapping.floor ? { floor: verdict_mapping.floor } : {}),
    };
  }

  return {
    ...extraFields,
    id: id.trim(),
    role,
    dialect,
    ...(expr !== undefined ? { expr } : {}),
    ...(wireSystemOne !== undefined ? { system_one: wireSystemOne } : {}),
    ...(reason?.trim() ? { reason: reason.trim() } : {}),
    ...(remediation?.trim() ? { remediation: remediation.trim() } : {}),
    ...(wireVerdictMapping ? { verdict_mapping: wireVerdictMapping } : {}),
  };
}

/**
 * Pure helper exported for unit testing: builds a `CreateMessagePolicyRequest`
 * or `PatchMessagePolicyRequest` from form state (steps-only, never emits
 * legacy `violation_rule` or `chain_source`). Preserves unknown step fields.
 */
export function buildPolicyPayload(input: {
  isEdit: boolean;
  existingRevision?: number | undefined;
  existingMode?: string | undefined;
  existingEnabled?: boolean | undefined;
  existingScope?: MessagePolicyScope | undefined;
  name: string;
  description: string;
  enabled: boolean;
  mode: MessagePolicyMode;
  surfaces: string[];
  allSenders: boolean;
  senderAgentIds: string[];
  recipientAgentIds: string[];
  steps: MessagePolicyStep[];
  onUncertain?: MessagePolicyOutcome | undefined;
  onFailed: MessagePolicyOutcome;
  onFailedReasons: FailedReasonOverride[];
  rejectReason: string;
  rejectRemediation: string;
}): CreateMessagePolicyRequest | PatchMessagePolicyRequest {
  const effectiveRecipientAgentIds = hasAgentRecipientSurface(input.surfaces)
    ? input.recipientAgentIds
    : [];
  const scope: MessagePolicyScope = {
    surfaces: [...input.surfaces],
    sender: input.allSenders
      ? { all_agents: true }
      : { all_agents: false, agent_ids: [...input.senderAgentIds] },
    recipient: {
      ...(effectiveRecipientAgentIds.length > 0
        ? { agent_ids: [...effectiveRecipientAgentIds] }
        : {}),
    },
  };

  const reasonMap: Record<string, MessagePolicyOutcome> = {};
  for (const ov of input.onFailedReasons) {
    if (ov.reason.trim()) {
      reasonMap[ov.reason.trim()] = ov.outcome;
    }
  }

  const cleanSteps: MessagePolicyStep[] = input.steps.map(serializeStepForWire);
  const hasJudgment = cleanSteps.some((s) => s.role === 'judgment');

  const includeMode =
    !input.isEdit || input.existingMode === undefined || input.mode !== input.existingMode;
  const includeEnabled =
    !input.isEdit || input.existingEnabled === undefined || input.enabled !== input.existingEnabled;
  const includeScope =
    !input.isEdit || input.existingScope === undefined || !scopesEqual(scope, input.existingScope);

  if (input.isEdit) {
    return {
      name: input.name.trim(),
      description: input.description.trim(),
      ...(includeEnabled ? { enabled: input.enabled } : {}),
      ...(includeMode ? { mode: input.mode } : {}),
      ...(includeScope ? { scope } : {}),
      steps: cleanSteps,
      ...(hasJudgment && input.onUncertain ? { on_uncertain: input.onUncertain } : {}),
      on_failed: input.onFailed,
      // R2: always send on_failed_reasons on PATCH (even `{}`) so removing all
      // overrides clears them on the server instead of leaving old overrides intact.
      on_failed_reasons: reasonMap,
      reject_reason: input.rejectReason.trim(),
      reject_remediation: input.rejectRemediation.trim(),
      ...(input.existingRevision !== undefined
        ? { expected_revision: input.existingRevision }
        : {}),
    };
  }

  return {
    name: input.name.trim(),
    description: input.description.trim(),
    enabled: input.enabled,
    mode: input.mode,
    scope,
    steps: cleanSteps,
    ...(hasJudgment && input.onUncertain ? { on_uncertain: input.onUncertain } : {}),
    on_failed: input.onFailed,
    ...(Object.keys(reasonMap).length > 0 ? { on_failed_reasons: reasonMap } : {}),
    reject_reason: input.rejectReason.trim(),
    reject_remediation: input.rejectRemediation.trim(),
  };
}

/**
 * Pure helper exported for unit testing: maps a `StructuredPolicyError` to
 * row-level errors (for Base A), verdict_mapping control errors, conflict state,
 * or banner.
 */
export function mapPolicyErrorToUi(
  err: StructuredPolicyError,
  steps: readonly MessagePolicyStep[]
): {
  isRevisionConflict: boolean;
  conflictExpected?: number | undefined;
  conflictCurrent?: number | undefined;
  rowErrors: Record<number, StepRowError>;
  verdictFieldErrors: Record<number, Record<string, string>>;
  onUncertainError?: string | undefined;
  bannerMessage: string;
} {
  if (
    err.status === 409 &&
    (err.code === 'revision_conflict' || err.details?.current_revision !== undefined)
  ) {
    return {
      isRevisionConflict: true,
      conflictExpected: err.details?.expected_revision,
      conflictCurrent: err.details?.current_revision,
      rowErrors: {},
      verdictFieldErrors: {},
      bannerMessage: err.message,
    };
  }

  const rowErrors: Record<number, StepRowError> = {};
  const verdictFieldErrors: Record<number, Record<string, string>> = {};
  const details = err.details;

  // 1. P3 422 details.step / details.role targeting
  if (err.status === 422 && details?.step) {
    const idx = steps.findIndex((s) => s.id === details.step);
    const roleLabel = details.role ? ` (${details.role})` : '';
    const msg = `${err.message}${roleLabel}`;
    if (idx >= 0) {
      const cat = details.role ? `role:${details.role}` : err.code || undefined;
      rowErrors[idx] = {
        ...(cat ? { category: cat } : {}),
        message: msg,
      };
    }
    return {
      isRevisionConflict: false,
      rowErrors,
      verdictFieldErrors,
      bannerMessage: `Step "${details.step}"${roleLabel}: ${err.message}`,
    };
  }

  // 2. 400 validation / invalid_rule / invalid_verdict_mapping / dialect targeting steps[N].*
  const stepFieldMatch = details?.field?.match(/^steps\[(\d+)\](?:\.(.+))?$/);
  if (stepFieldMatch) {
    const idx = Number.parseInt(stepFieldMatch[1], 10);
    const subPath = stepFieldMatch[2] ?? '';
    if (Number.isInteger(idx) && idx >= 0) {
      const cat = details?.category || err.code || undefined;
      rowErrors[idx] = {
        ...(details?.path ? { path: details.path } : {}),
        ...(details?.line !== undefined ? { line: details.line } : {}),
        ...(details?.column !== undefined ? { column: details.column } : {}),
        ...(cat ? { category: cat } : {}),
        message: err.message,
      };
      if (subPath === 'verdict_mapping' || subPath.startsWith('verdict_mapping.')) {
        const vmKey = subPath === 'verdict_mapping' ? '' : subPath.slice('verdict_mapping.'.length);
        verdictFieldErrors[idx] = {
          ...(verdictFieldErrors[idx] ?? {}),
          [vmKey]: err.message,
        };
      }
    }
  }

  const onUncertainError = details?.field === 'on_uncertain' ? err.message : undefined;

  return {
    isRevisionConflict: false,
    rowErrors,
    verdictFieldErrors,
    ...(onUncertainError ? { onUncertainError } : {}),
    bannerMessage: err.message,
  };
}

@customElement('scion-message-policy-form')
export class ScionMessagePolicyForm extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);
  @property({ type: String })
  projectId = '';

  /** Policy being edited, or `null` when creating a new policy. */
  @property({ type: Object })
  policy: MessagePolicy | null = null;

  /** Hub coverage metadata from list/get responses. */
  @property({ type: Object })
  coverage: CoverageInfo | null = null;

  /** Admitted chain-authoring capabilities from the server CAP contract. */
  @property({ type: Object })
  chainCapabilities: ChainAuthoringCapabilities = DISABLED_CHAIN_CAPABILITIES;

  /** Project agents for optional sender/recipient ID selection. */
  @property({ type: Array })
  agents: ProjectAgentSummary[] = [];

  /** Whether the `hub.system_one` experiment is enabled in the browser/hub. */
  @property({ type: Boolean })
  systemOneEnabled = false;

  @state() private replacingLegacy = false;
  @state() private expandedFieldsRef = new Set<number>();
  @state() private failureSectionExpanded = false;
  @state() private expandedFailureHints = new Set<number>();

  @state() private name = '';
  @state() private description = '';
  @state() private enabled = true;
  @state() private mode: MessagePolicyMode = 'enforce';
  @state() private selectedSurfaces: string[] = [];
  @state() private allSenders = true;
  @state() private senderAgentIds: string[] = [];
  @state() private recipientAgentIds: string[] = [];

  @state() private steps: MessagePolicyStep[] = [];
  @state() private onUncertain: MessagePolicyOutcome = 'admit';
  @state() private onFailed: MessagePolicyOutcome = 'reject';
  @state() private onFailedReasons: FailedReasonOverride[] = [];
  @state() private rejectReason = '';
  @state() private rejectRemediation = '';

  @state() private saving = false;
  @state() private reloading = false;
  @state() private presets: MessagePolicyPreset[] = [];
  @state() private selectedPresetId = '';
  private presetsLoaded = false;
  @state() private formError: string | null = null;
  @state() private onUncertainError: string | null = null;
  @state() private rowErrors: Record<number, StepRowError> = {};
  @state() private verdictFieldErrors: Record<number, Record<string, string>> = {};
  @state() private revisionConflict: {
    message: string;
    expected?: number | undefined;
    current?: number | undefined;
  } | null = null;
  @state() private pendingSaveConfirm: PendingSaveConfirm | null = null;

  @state() private discoveryAvailable = false;
  @state() private discoveredInstances: SystemOneAvailableInstanceMeta[] = [];
  @state() private allowlistedInstances: string[] = [];
  @state() private allowlistLoaded = false;

  private initializedForId: string | null | undefined = undefined;
  private discoveryLoadKey = '';

  static override styles = css`
    ${keyboardSafeDialogStyles}

    :host {
      display: block;
    }

    .form-root {
      display: flex;
      flex-direction: column;
      gap: 1.25rem;
    }

    .section {
      display: flex;
      flex-direction: column;
      gap: 0.75rem;
      padding: 1rem;
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
    }

    .section-header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .section-title {
      font-size: 0.875rem;
      font-weight: 600;
      color: var(--scion-text);
      margin: 0;
    }

    .field-grid {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(220px, 1fr));
      gap: 0.75rem;
    }

    .checkbox-group {
      display: flex;
      flex-wrap: wrap;
      gap: 0.75rem;
      align-items: center;
    }

    .field-label {
      font-size: 0.8125rem;
      font-weight: 600;
      color: var(--scion-text);
      margin-bottom: 0.25rem;
      display: block;
    }

    .help-text {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
      margin: 0;
    }

    .inline-error {
      display: flex;
      align-items: flex-start;
      gap: 0.375rem;
      font-size: 0.75rem;
      color: var(--sl-color-danger-700);
      background: var(--sl-color-danger-50);
      border: 1px solid var(--sl-color-danger-200);
      border-radius: var(--scion-radius-sm);
      padding: 0.375rem 0.5rem;
      white-space: pre-wrap;
    }

    .error-pos {
      font-family: var(--scion-font-mono);
      font-weight: 600;
      flex-shrink: 0;
    }

    .step-body {
      display: flex;
      flex-direction: column;
      gap: 0.5rem;
    }

    .step-reject-fields {
      display: grid;
      grid-template-columns: repeat(auto-fit, minmax(200px, 1fr));
      gap: 0.5rem;
    }

    .fields-ref {
      padding: 0.625rem 0.75rem;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
      font-size: 0.75rem;
    }

    .fields-ref ul {
      margin: 0.25rem 0 0 0;
      padding-left: 1.125rem;
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
    }

    .fields-ref code {
      font-family: var(--scion-font-mono);
      color: var(--scion-text);
    }

    .override-row {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      flex-wrap: wrap;
    }

    .override-row sl-select {
      min-width: 180px;
    }

    .form-footer {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      flex-wrap: wrap;
      padding-top: 0.5rem;
      border-top: 1px solid var(--scion-border);
    }

    .section-toggle {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      width: 100%;
      padding: 0;
      border: none;
      background: transparent;
      color: var(--scion-text);
      font: inherit;
      cursor: pointer;
      text-align: left;
    }

    .section-toggle:hover {
      color: var(--scion-primary);
    }

    .footer-actions {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      margin-left: auto;
    }

    .conflict-actions {
      margin-top: 0.5rem;
    }

    @media (max-width: 640px) {
      .step-meta-row {
        grid-template-columns: 1fr;
      }
    }
  `;

  private get effectiveCapabilities(): ChainAuthoringCapabilities {
    return sanitizeChainAuthoringCapabilities(this.chainCapabilities);
  }

  private get admittedChainSurfaces(): readonly string[] {
    return this.effectiveCapabilities.surfaces;
  }

  private get admittedChainModes(): readonly MessagePolicyMode[] {
    return this.effectiveCapabilities.modes;
  }

  private get admittedChainRoles(): readonly ('guard' | 'violation')[] {
    // U2 only authors CEL role+dialect pairs ({guard, cel}, {violation, cel}); judgment is U2b.
    const roles: Array<'guard' | 'violation'> = [];
    for (const pair of this.effectiveCapabilities.step_kinds) {
      if (pair.dialect === 'cel' && (pair.role === 'guard' || pair.role === 'violation')) {
        if (!roles.includes(pair.role)) roles.push(pair.role);
      }
    }
    return roles;
  }

  private roleTooltipLinesForDialect(dialect: string): string[] {
    if (dialect === 'system_one') {
      return [SYSTEM_ONE_ROLE_TOOLTIP_MAP.judgment];
    }
    const admitted = new Set(this.admittedChainRoles);
    const lines: string[] = [];
    if (admitted.has('violation')) lines.push(CEL_ROLE_TOOLTIP_MAP.violation);
    if (admitted.has('guard')) lines.push(CEL_ROLE_TOOLTIP_MAP.guard);
    return lines;
  }

  private get canAuthorJudgment(): boolean {
    return hasJudgmentStepAdmission(this.effectiveCapabilities, this.systemOneEnabled);
  }

  private get judgmentStepCount(): number {
    return this.steps.filter((s) => s.role === 'judgment' || s.dialect === 'system_one').length;
  }

  private get maxJudgmentSteps(): number {
    return this.effectiveCapabilities.max_judgment_steps ?? 0;
  }

  private get hasAnyJudgmentStep(): boolean {
    return this.judgmentStepCount > 0;
  }

  private get admittedDialects(): StepDialectAdmission[] {
    const out: StepDialectAdmission[] = [];
    const hasCel = this.effectiveCapabilities.step_kinds.some(
      (pair) => pair.dialect === 'cel' && (pair.role === 'guard' || pair.role === 'violation')
    );
    if (hasCel) {
      out.push({ dialect: 'cel', admitted: true, label: 'CEL' });
    }
    if (this.canAuthorJudgment) {
      out.push({ dialect: 'system_one', admitted: true, label: 'System One' });
    } else {
      out.push({
        dialect: 'system_one',
        admitted: false,
        label: 'System One',
        reason: this.systemOneEnabled
          ? 'System One judgment steps are not admitted by this hub'
          : 'System One is disabled; existing judgment steps are read-only',
      });
    }
    return out;
  }

  private get eligibleDiscoveredInstances(): SystemOneAvailableInstanceMeta[] {
    const allowSet = new Set(this.allowlistedInstances);
    return this.discoveredInstances.filter((inst) => inst.enabled && allowSet.has(inst.name));
  }

  private async loadSystemOneDiscovery(): Promise<void> {
    if (!this.projectId || !this.canAuthorJudgment) return;
    const key = `${this.projectId}:${this.canAuthorJudgment}`;
    if (this.discoveryLoadKey === key) return;
    this.discoveryLoadKey = key;

    const base = `/api/v1/projects/${encodeURIComponent(this.projectId)}/system-one`;
    const fetchOpts = { authErrors: 'caller' as const, suppressAccessDeniedToast: true };

    try {
      const [availRes, allowRes] = await Promise.all([
        apiFetch(`${base}/available-instances`, fetchOpts),
        apiFetch(`${base}/instances`, fetchOpts),
      ]);
      if (!this.isConnected || this.discoveryLoadKey !== key) return;

      if (availRes.ok) {
        const data = (await availRes.json()) as { instances?: SystemOneAvailableInstanceMeta[] };
        this.discoveredInstances = Array.isArray(data.instances) ? data.instances : [];
        this.discoveryAvailable = true;
      } else {
        this.discoveredInstances = [];
        this.discoveryAvailable = false;
      }

      if (allowRes.ok) {
        const data = (await allowRes.json()) as { instances?: string[] };
        this.allowlistedInstances = Array.isArray(data.instances) ? data.instances : [];
        this.allowlistLoaded = true;
      } else {
        this.allowlistedInstances = [];
        this.allowlistLoaded = false;
      }
      this.autoBindSelectedPresetInstance();
    } catch {
      if (!this.isConnected || this.discoveryLoadKey !== key) return;
      this.discoveredInstances = [];
      this.discoveryAvailable = false;
      this.allowlistedInstances = [];
      this.allowlistLoaded = false;
    }
  }

  private get effectiveMaxSteps(): number {
    return this.effectiveCapabilities.max_steps;
  }

  private get canAuthorChain(): boolean {
    const caps = this.effectiveCapabilities;
    return (
      caps.enabled &&
      caps.max_steps > 0 &&
      this.admittedChainSurfaces.length > 0 &&
      this.admittedChainModes.length > 0 &&
      this.admittedChainRoles.length > 0 &&
      this.admittedDialects.length > 0
    );
  }

  private get offeredSurfaces(): readonly string[] {
    return this.admittedChainSurfaces;
  }

  private get offeredModes(): readonly MessagePolicyMode[] {
    return this.admittedChainModes;
  }

  private get defaultChainMode(): MessagePolicyMode {
    // O1: always prefer shadow when admitted, independent of CAP modes list order.
    if (this.admittedChainModes.includes('shadow')) {
      return 'shadow';
    }
    return this.admittedChainModes[0] ?? 'enforce';
  }

  private get storedModeNotAdmitted(): boolean {
    return Boolean(this.policy && !this.admittedChainModes.includes(this.mode));
  }

  private get storedSurfacesNotAdmitted(): string[] {
    if (!this.policy) {
      return [];
    }
    const admitted = new Set(this.admittedChainSurfaces);
    return this.selectedSurfaces.filter((s) => !admitted.has(s));
  }

  override connectedCallback(): void {
    super.connectedCallback();
    this.syncFromPolicy();
    if (!this.policy && this.canAuthorChain) {
      void this.loadPresets();
    }
    if (this.canAuthorJudgment && this.projectId) {
      void this.loadSystemOneDiscovery();
    }
  }

  override willUpdate(changed: Map<string, unknown>): void {
    if (changed.has('policy')) {
      const nextKey = this.policy ? `${this.policy.id}:${this.policy.revision}` : null;
      if (nextKey !== this.initializedForId) {
        this.syncFromPolicy();
      }
      if (!this.policy && this.canAuthorChain) {
        void this.loadPresets();
      }
    }
    // Never silently clamp an existing stored policy when capabilities change (R1).
    if (changed.has('chainCapabilities') && !this.policy) {
      this.clampNewChainFieldsToCapabilities();
    }
    if (
      (changed.has('projectId') ||
        changed.has('systemOneEnabled') ||
        changed.has('chainCapabilities')) &&
      this.canAuthorJudgment &&
      this.projectId
    ) {
      void this.loadSystemOneDiscovery();
    }
  }

  private async loadPresets(): Promise<void> {
    if (this.policy || !this.canAuthorChain || this.presetsLoaded) return;
    this.presetsLoaded = true;
    try {
      const res = await apiFetch('/api/v1/message-policy-presets', {
        authErrors: 'caller',
        suppressAccessDeniedToast: true,
      });
      if (!this.isConnected) return;
      if (!res.ok) {
        this.presets = [];
        return;
      }
      const data = (await res.json()) as { presets?: MessagePolicyPreset[] };
      this.presets = Array.isArray(data.presets) ? data.presets : [];
    } catch {
      if (!this.isConnected) return;
      this.presets = [];
    }
  }

  private eligibleInstancesForPreset(
    preset: MessagePolicyPreset
  ): SystemOneAvailableInstanceMeta[] {
    const reqs = preset.system_one_requirements;
    return this.eligibleDiscoveredInstances.filter((inst) => {
      if (!reqs?.primitives?.length) return true;
      for (const prim of reqs.primitives) {
        if (!inst.questionTypes?.includes(prim)) return false;
        if (reqs.requires_distribution) {
          const completeness = inst.distributionCompleteness?.[prim];
          if (completeness !== 'complete' && completeness !== 'partial') {
            return false;
          }
        }
      }
      return true;
    });
  }

  private autoBindSelectedPresetInstance(): void {
    if (this.policy || !this.selectedPresetId) return;
    const preset = this.presets.find((p) => p.id === this.selectedPresetId);
    if (!preset || !preset.requires_system_one) return;
    const eligible = this.eligibleInstancesForPreset(preset);
    if (eligible.length !== 1) return;
    const soleName = eligible[0].name;
    let changed = false;
    const nextSteps = this.steps.map((st) => {
      if (st.role !== 'judgment' || st.dialect !== 'system_one') return st;
      const parsed = parseJudgmentSpec(st.system_one);
      if (parsed.boundInstance) return st;
      changed = true;
      return {
        ...st,
        system_one: updateSpecBoundInstance(st.system_one, soleName),
      };
    });
    if (changed) {
      this.steps = nextSteps;
    }
  }

  private applyPreset(presetId: string): void {
    this.selectedPresetId = presetId;
    if (!presetId) return;
    const preset = this.presets.find((p) => p.id === presetId);
    if (!preset) return;

    const pol = preset.policy;
    this.name = pol.name;
    this.description = pol.description ?? '';
    this.enabled = pol.enabled ?? true;
    this.mode = this.admittedChainModes.includes(pol.mode) ? pol.mode : this.defaultChainMode;

    const admittedSet = new Set(this.admittedChainSurfaces);
    const filteredSurfaces = (pol.scope?.surfaces ?? []).filter((s) => admittedSet.has(s));
    this.selectedSurfaces =
      filteredSurfaces.length > 0
        ? filteredSurfaces
        : this.offeredSurfaces.length > 0
          ? [this.offeredSurfaces[0]]
          : [];
    this.allSenders = pol.scope?.sender?.all_agents ?? true;
    this.senderAgentIds = [...(pol.scope?.sender?.agent_ids ?? [])];
    this.recipientAgentIds = [];

    this.onUncertain = pol.on_uncertain === 'reject' ? 'reject' : 'admit';
    this.onFailed = pol.on_failed === 'reject' ? 'reject' : 'admit';
    this.onFailedReasons = Object.entries(pol.on_failed_reasons ?? {}).map(([reason, outcome]) => ({
      reason,
      outcome: outcome === 'reject' ? 'reject' : 'admit',
    }));
    this.rejectReason = pol.reject_reason ?? '';
    this.rejectRemediation = pol.reject_remediation ?? '';

    const eligible = preset.requires_system_one ? this.eligibleInstancesForPreset(preset) : [];
    const soleInstance = eligible.length === 1 ? eligible[0].name : undefined;

    this.steps = (pol.steps ?? []).map((st) => {
      const cloned: MessagePolicyStep = {
        ...st,
        ...(st.verdict_mapping
          ? {
              verdict_mapping: {
                ...st.verdict_mapping,
                ...(st.verdict_mapping.answer_match
                  ? { answer_match: { ...st.verdict_mapping.answer_match } }
                  : {}),
                ...(st.verdict_mapping.floor ? { floor: { ...st.verdict_mapping.floor } } : {}),
              },
            }
          : {}),
      };
      if (cloned.role === 'judgment' && cloned.dialect === 'system_one') {
        const formatted = stringifySystemOneSpec(cloned.system_one);
        cloned.system_one = soleInstance
          ? updateSpecBoundInstance(formatted, soleInstance)
          : formatted;
      }
      return cloned;
    });

    this.formError = null;
    this.onUncertainError = null;
    this.rowErrors = {};
    this.verdictFieldErrors = {};
  }

  private syncFromPolicy(): void {
    const p = this.policy;
    this.initializedForId = p ? `${p.id}:${p.revision}` : null;
    this.formError = null;
    this.onUncertainError = null;
    this.rowErrors = {};
    this.verdictFieldErrors = {};
    this.revisionConflict = null;
    this.pendingSaveConfirm = null;
    this.failureSectionExpanded = false;
    this.expandedFieldsRef = new Set();
    this.expandedFailureHints = new Set();

    if (!p) {
      this.replacingLegacy = false;
      this.selectedPresetId = '';
      this.name = '';
      this.description = '';
      this.enabled = true;
      this.mode = this.defaultChainMode;
      this.selectedSurfaces = this.offeredSurfaces.length > 0 ? [this.offeredSurfaces[0]] : [];
      this.allSenders = true;
      this.senderAgentIds = [];
      this.recipientAgentIds = [];
      this.steps = [this.makeDefaultStep('violation', 'violation_1')];
      this.onUncertain = 'admit';
      this.onFailed = 'reject';
      this.onFailedReasons = [];
      this.rejectReason = '';
      this.rejectRemediation = '';
      return;
    }

    const isLegacy = isLegacyFormatPolicy(p);
    this.replacingLegacy = isLegacy;
    this.name = p.name;
    this.description = p.description ?? '';
    this.enabled = p.enabled;
    this.mode = p.mode === 'enforce' ? 'enforce' : 'shadow';
    // E1: project effective surfaces when legacy `scope.recipient.kinds` is non-empty
    // so kinds-narrowed stored rows do not silently widen on subsequent scope edits.
    this.selectedSurfaces = projectEffectiveSurfaces(p.scope);
    this.allSenders = p.scope?.sender?.all_agents || !p.scope?.sender?.agent_ids?.length;
    this.senderAgentIds = [...(p.scope?.sender?.agent_ids ?? [])];
    // F1: tolerate legacy `scope.recipient.kinds` in GET responses by ignoring it on read
    // and never echoing it back in create/PATCH payloads.
    this.recipientAgentIds = [...(p.scope?.recipient?.agent_ids ?? [])];
    // R-A Update 2: "Replace with steps" opens with EMPTY steps (no prefill from legacy rules).
    // Keep original step references so untouched rows pass by reference (Base A).
    this.steps = isLegacy
      ? [this.makeDefaultStep('violation', 'violation')]
      : (p.steps ?? []).slice();
    this.onUncertain = p.on_uncertain === 'reject' ? 'reject' : 'admit';
    this.onFailed = p.on_failed === 'admit' ? 'admit' : 'reject';
    this.onFailedReasons = Object.entries(p.on_failed_reasons ?? {}).map(([reason, outcome]) => ({
      reason,
      outcome: outcome === 'admit' ? 'admit' : 'reject',
    }));
    this.rejectReason = p.reject_reason ?? '';
    this.rejectRemediation = p.reject_remediation ?? '';
    // R1: Do NOT silently clamp an existing policy's stored mode or surfaces.
  }

  private clampNewChainFieldsToCapabilities(): void {
    const admittedModes = this.admittedChainModes;
    if (admittedModes.length > 0 && !admittedModes.includes(this.mode)) {
      this.mode = this.defaultChainMode;
    }
    const admittedSurfaces = new Set(this.admittedChainSurfaces);
    const filtered = this.selectedSurfaces.filter((s) => admittedSurfaces.has(s));
    if (filtered.length !== this.selectedSurfaces.length) {
      this.selectedSurfaces =
        filtered.length > 0
          ? filtered
          : this.admittedChainSurfaces.length > 0
            ? [this.admittedChainSurfaces[0]]
            : [];
    }
  }

  private makeDefaultStep(
    preferredRole?: 'guard' | 'violation',
    preferredId?: string
  ): MessagePolicyStep {
    const roles = this.admittedChainRoles;
    const role: 'guard' | 'violation' =
      preferredRole && roles.includes(preferredRole)
        ? preferredRole
        : roles.includes('violation')
          ? 'violation'
          : (roles[0] ?? 'violation');
    const id = preferredId ?? nextAutoStepId(role, this.steps);
    return {
      id,
      role,
      dialect: 'cel',
      expr: '',
    };
  }

  private toggleSurface(surface: string, checked: boolean): void {
    if (checked) {
      if (!this.selectedSurfaces.includes(surface)) {
        this.selectedSurfaces = [...this.selectedSurfaces, surface];
      }
    } else {
      this.selectedSurfaces = this.selectedSurfaces.filter((s) => s !== surface);
    }
  }

  private toggleFieldsRef(key: number): void {
    const next = new Set(this.expandedFieldsRef);
    if (next.has(key)) {
      next.delete(key);
    } else {
      next.add(key);
    }
    this.expandedFieldsRef = next;
  }

  private toggleFailureHints(key: number): void {
    const next = new Set(this.expandedFailureHints);
    if (next.has(key)) {
      next.delete(key);
    } else {
      next.add(key);
    }
    this.expandedFailureHints = next;
  }

  private renderOptionalFailureHints(
    ctx: StepBodyRenderContext<StepListStep>,
    step: MessagePolicyStep,
    isReadonly: boolean
  ): TemplateResult {
    const key = ctx.rowKey;
    const isOpen = this.expandedFailureHints.has(key);
    return html`
      <div
        data-step-failure-hints=${ctx.index}
        style="display: flex; flex-direction: column; gap: 0.375rem;"
      >
        <button
          type="button"
          aria-expanded=${String(isOpen)}
          data-step-failure-hints-toggle=${ctx.index}
          style="display: inline-flex; align-items: center; gap: 0.25rem; align-self: flex-start; padding: 0; border: none; background: transparent; color: var(--scion-text-muted); font-size: 0.75rem; font-weight: 500; cursor: pointer;"
          @click=${() => this.toggleFailureHints(key)}
        >
          <sl-icon name=${isOpen ? 'chevron-down' : 'chevron-right'}></sl-icon>
          <span>Optional failure hints</span>
        </button>
        ${isOpen
          ? html`
              <div
                class="step-reject-fields"
                data-step-failure-hints-body=${ctx.index}
                style="display: grid; grid-template-columns: repeat(auto-fit, minmax(200px, 1fr)); gap: 0.5rem;"
              >
                <sl-input
                  size="small"
                  label="Step reject reason (optional)"
                  ?disabled=${isReadonly}
                  .value=${step.reason ?? ''}
                  data-step-reason-input=${ctx.index}
                  @sl-input=${(e: Event) => {
                    const inp = e.target as HTMLInputElement;
                    const nextStep: MessagePolicyStep = { ...step, reason: inp.value };
                    ctx.onChange(nextStep);
                  }}
                ></sl-input>
                <sl-input
                  size="small"
                  label="Step remediation (optional)"
                  ?disabled=${isReadonly}
                  .value=${step.remediation ?? ''}
                  data-step-remediation-input=${ctx.index}
                  @sl-input=${(e: Event) => {
                    const inp = e.target as HTMLInputElement;
                    const nextStep: MessagePolicyStep = { ...step, remediation: inp.value };
                    ctx.onChange(nextStep);
                  }}
                ></sl-input>
              </div>
            `
          : nothing}
      </div>
    `;
  }

  private get stepSlotRenderers(): StepRowSlotRenderers<StepListStep> {
    return {
      badge: (ctx: StepBodyRenderContext<StepListStep>) => {
        const step = ctx.step as MessagePolicyStep;
        const isJudgment = step.role === 'judgment' || step.dialect === 'system_one';
        const isReadonly = ctx.readonly || (isJudgment && !this.systemOneEnabled);
        const idError = isReadonly ? null : validateStepId(step.id);

        return html`
          <div
            data-step-id-field=${ctx.index}
            style="display: flex; flex-direction: column; gap: 0.125rem; min-width: 150px; flex: 1;"
          >
            <sl-input
              size="small"
              label="Step ID"
              placeholder="e.g. violation_1"
              ?disabled=${isReadonly}
              .value=${step.id}
              data-step-id-input=${ctx.index}
              @sl-input=${(e: Event) => {
                const inp = e.target as HTMLInputElement;
                const nextStep: MessagePolicyStep = { ...step, id: inp.value };
                ctx.onChange(nextStep);
              }}
            ></sl-input>
            ${idError
              ? html`
                  <div
                    role="alert"
                    data-step-id-error=${ctx.index}
                    style="font-size: 0.72rem; color: var(--sl-color-danger-700, #b91c1c);"
                  >
                    ${idError}
                  </div>
                `
              : nothing}
          </div>
        `;
      },
      afterDialect: (ctx: StepBodyRenderContext<StepListStep>) => {
        const step = ctx.step as MessagePolicyStep;
        const isSystemOneDialect = step.dialect === 'system_one';
        const isJudgment = step.role === 'judgment' || isSystemOneDialect;
        const isReadonly = ctx.readonly || (isJudgment && !this.systemOneEnabled);
        const admittedCelRoles = this.admittedChainRoles;
        const tooltipLines = this.roleTooltipLinesForDialect(step.dialect);

        return html`
          <div
            data-step-role-field=${ctx.index}
            style="display: flex; align-items: flex-end; gap: 0.25rem; flex-shrink: 0;"
          >
            <sl-select
              size="small"
              label="Role"
              hoist
              style="min-width: 120px;"
              ?disabled=${isReadonly}
              .value=${step.role}
              data-step-role-select=${ctx.index}
              @sl-change=${(e: Event) => {
                if (isReadonly) return;
                const sel = e.target as HTMLSelectElement;
                const nextRole = sel.value as MessagePolicyStepRole;
                // Selecting a role must never act as an implicit dialect switch.
                if (!isValidRoleDialectPair(nextRole, step.dialect)) {
                  sel.value = step.role;
                  return;
                }
                if (nextRole === step.role) return;
                const replacement = buildStepForRoleSwitch(step, nextRole, this.steps, ctx.index);
                ctx.onChange(replacement);
              }}
            >
              ${isSystemOneDialect
                ? html`<sl-option value="judgment">Judgment</sl-option>`
                : html`
                    ${admittedCelRoles.map(
                      (r) =>
                        html`<sl-option value=${r}
                          >${r === 'guard' ? 'Guard' : 'Violation'}</sl-option
                        >`
                    )}
                  `}
            </sl-select>
            <sl-tooltip hoist data-step-role-tooltip=${ctx.index}>
              <div
                slot="content"
                data-role-tooltip-content
                style="display: flex; flex-direction: column; gap: 0.25rem; text-align: left; white-space: normal;"
              >
                ${tooltipLines.map(
                  (line) => html`<div data-role-tooltip-line style="display: block;">${line}</div>`
                )}
              </div>
              <sl-icon-button
                name="info-circle"
                label="Role descriptions"
                data-step-role-info=${ctx.index}
              ></sl-icon-button>
            </sl-tooltip>
          </div>
        `;
      },
      detail: (ctx: StepBodyRenderContext<StepListStep>) => {
        const step = ctx.step as MessagePolicyStep;
        if (step.role !== 'judgment' && step.dialect !== 'system_one') {
          return nothing;
        }
        const parsed = parseJudgmentSpec(step.system_one);
        const boundName = parsed.boundInstance ?? '';
        const boundMeta = boundName
          ? (this.discoveredInstances.find((i) => i.name === boundName) ?? null)
          : null;
        const isReadonly = ctx.readonly || !this.systemOneEnabled;

        return html`
          <scion-judgment-verdict-controls
            data-step-verdict-controls=${ctx.index}
            .value=${step.verdict_mapping}
            .questions=${parsed.questions}
            .judgmentMapping=${this.effectiveCapabilities.judgment_mapping ??
            EMPTY_JUDGMENT_MAPPING}
            .boundInstanceName=${boundName}
            .boundInstanceMeta=${boundMeta}
            .eligibleInstances=${this.eligibleDiscoveredInstances}
            .allowlistedNames=${this.allowlistedInstances}
            .discoveryAvailable=${this.discoveryAvailable}
            .systemOneEnabled=${this.systemOneEnabled}
            .readonly=${isReadonly}
            .fieldErrors=${this.verdictFieldErrors[ctx.index] ?? {}}
            @verdict-mapping-changed=${(
              e: CustomEvent<{ value: MessagePolicyVerdictMapping | undefined }>
            ) => {
              if (isReadonly) return;
              const next: MessagePolicyStep = { ...step };
              if (e.detail.value) {
                next.verdict_mapping = e.detail.value;
              } else {
                delete next.verdict_mapping;
              }
              ctx.onChange(next);
            }}
          ></scion-judgment-verdict-controls>
        `;
      },
    };
  }

  private get stepRenderers(): StepDialectRenderers<StepListStep> {
    return {
      cel: (ctx: StepBodyRenderContext<StepListStep>) => {
        const step = ctx.step as MessagePolicyStep;
        const hasErr = Boolean(this.rowErrors[ctx.index]);

        const rowKey = ctx.rowKey;
        const showFieldsRef = this.expandedFieldsRef.has(rowKey);

        return html`
          <div class="step-body" data-chain-step-body=${ctx.index} data-cel-step-body=${ctx.index}>
            <div>
              <div
                style="display: flex; align-items: center; justify-content: space-between; gap: 0.5rem; margin-bottom: 0.25rem;"
              >
                <label class="field-label" style="margin: 0;" for=${`step-cel-${ctx.index}`}
                  >CEL expression</label
                >
                <sl-button
                  size="small"
                  variant="text"
                  data-toggle-fields-ref=${ctx.index}
                  @click=${() => {
                    this.toggleFieldsRef(rowKey);
                  }}
                >
                  ${showFieldsRef ? 'Hide fields reference' : 'Fields reference'}
                </sl-button>
              </div>
              ${showFieldsRef
                ? html`
                    <div
                      class="fields-ref"
                      data-fields-reference
                      data-fields-reference-step=${ctx.index}
                      style="margin-bottom: 0.5rem; padding: 0.5rem 0.625rem; background: var(--scion-surface); border: 1px solid var(--scion-border); border-radius: var(--scion-radius-sm); font-size: 0.75rem;"
                    >
                      <strong>CEL activation fields</strong>
                      <ul style="margin: 0.25rem 0 0 0; padding-left: 1.125rem;">
                        ${CEL_FIELDS_REFERENCE.map(
                          (f) => html`<li><code>${f.field}</code> — ${f.desc}</li>`
                        )}
                      </ul>
                    </div>
                  `
                : nothing}
              <textarea
                id=${`step-cel-${ctx.index}`}
                class="spec-textarea ${hasErr ? 'has-error' : ''}"
                aria-label="CEL expression"
                aria-invalid=${hasErr ? 'true' : 'false'}
                spellcheck="false"
                ?readonly=${ctx.readonly}
                placeholder=${step.role === 'guard'
                  ? "message.surface == 'agent_to_user'"
                  : "message.body.contains('FORBIDDEN')"}
                .value=${step.expr ?? ''}
                data-step-expr=${ctx.index}
                @input=${(e: Event) => {
                  const ta = e.target as HTMLTextAreaElement;
                  const nextStep: MessagePolicyStep = { ...step, expr: ta.value };
                  ctx.onChange(nextStep);
                }}
              ></textarea>
            </div>
            ${step.role === 'violation'
              ? this.renderOptionalFailureHints(ctx, step, ctx.readonly)
              : nothing}
          </div>
        `;
      },
      system_one: (ctx: StepBodyRenderContext<StepListStep>) => {
        const step = ctx.step as MessagePolicyStep;
        const isReadonly = ctx.readonly || !this.systemOneEnabled;
        const specStr = stringifySystemOneSpec(step.system_one);
        const parsed = parseJudgmentSpec(step.system_one);
        const rowErr = this.rowErrors[ctx.index];
        const specErr: SystemOneSpecError | undefined =
          rowErr && !this.verdictFieldErrors[ctx.index]
            ? {
                ...(rowErr.path ? { path: rowErr.path } : {}),
                ...(rowErr.line !== undefined ? { line: rowErr.line } : {}),
                ...(rowErr.column !== undefined ? { column: rowErr.column } : {}),
                message: rowErr.message,
              }
            : undefined;
        const showExactNameFallback =
          this.systemOneEnabled &&
          !isReadonly &&
          !this.discoveryAvailable &&
          this.allowlistedInstances.length === 0;

        return html`
          <div
            class="step-body"
            data-chain-step-body=${ctx.index}
            data-judgment-step-body=${ctx.index}
          >
            ${this.systemOneEnabled
              ? html`
                  <scion-system-one-instance-picker
                    data-step-instance-picker=${ctx.index}
                    .projectId=${this.projectId}
                    .value=${parsed.boundInstance}
                    .readonly=${isReadonly}
                    @value-changed=${(e: CustomEvent<{ value: string | undefined }>) => {
                      if (isReadonly) return;
                      const updatedJson = updateSpecBoundInstance(step.system_one, e.detail.value);
                      const nextStep: MessagePolicyStep = { ...step, system_one: updatedJson };
                      ctx.onChange(nextStep);
                    }}
                  ></scion-system-one-instance-picker>
                  ${showExactNameFallback
                    ? html`
                        <sl-input
                          size="small"
                          label="Exact instance name (optional)"
                          placeholder="Enter exact instance name (validated on save)"
                          .value=${parsed.boundInstance ?? ''}
                          data-judgment-instance-exact-input=${ctx.index}
                          @sl-input=${(e: Event) => {
                            const val = (e.target as HTMLInputElement).value.trim() || undefined;
                            const updatedJson = updateSpecBoundInstance(step.system_one, val);
                            const nextStep: MessagePolicyStep = {
                              ...step,
                              system_one: updatedJson,
                            };
                            ctx.onChange(nextStep);
                          }}
                        ></sl-input>
                      `
                    : nothing}
                `
              : html`
                  <div class="help-text" data-judgment-system-one-off-readonly=${ctx.index}>
                    System One is off — this judgment step is read-only and will be preserved.
                    ${parsed.boundInstance
                      ? html` Bound instance: <span class="mono">${parsed.boundInstance}</span>.`
                      : nothing}
                  </div>
                `}

            <scion-system-one-spec-editor
              data-step-system-one-editor=${ctx.index}
              .value=${specStr}
              .readonly=${isReadonly}
              .errors=${specErr}
              @value-changed=${(e: CustomEvent<{ value: string }>) => {
                if (isReadonly) return;
                const nextStep: MessagePolicyStep = { ...step, system_one: e.detail.value };
                ctx.onChange(nextStep);
              }}
            ></scion-system-one-spec-editor>

            ${step.verdict_mapping?.verdict === 'reject'
              ? this.renderOptionalFailureHints(ctx, step, isReadonly)
              : nothing}
          </div>
        `;
      },
      '*': (ctx: StepBodyRenderContext<StepListStep>) => {
        const step = ctx.step as MessagePolicyStep;
        return html`
          <div class="help-text" data-step-readonly-fallback=${ctx.index}>
            Read-only step (${step.role} / ${step.dialect}${step.id ? `: ${step.id}` : ''})
          </div>
        `;
      },
    };
  }

  public getInlineSpec(): MessagePolicyInlineSpec {
    const payload = buildPolicyPayload({
      isEdit: false,
      name: this.name || 'inline-draft',
      description: this.description,
      enabled: this.enabled,
      mode: this.mode,
      surfaces: this.selectedSurfaces,
      allSenders: this.allSenders,
      senderAgentIds: this.senderAgentIds,
      recipientAgentIds: this.recipientAgentIds,
      steps: this.steps,
      onUncertain: this.hasAnyJudgmentStep ? this.onUncertain : undefined,
      onFailed: this.onFailed,
      onFailedReasons: this.onFailedReasons,
      rejectReason: this.rejectReason,
      rejectRemediation: this.rejectRemediation,
    }) as CreateMessagePolicyRequest;
    return {
      ...(payload.name !== undefined ? { name: payload.name } : {}),
      ...(payload.description !== undefined ? { description: payload.description } : {}),
      ...(payload.mode !== undefined ? { mode: payload.mode } : {}),
      ...(payload.scope !== undefined ? { scope: payload.scope } : {}),
      steps: payload.steps,
      ...(payload.on_uncertain !== undefined ? { on_uncertain: payload.on_uncertain } : {}),
      ...(payload.on_failed !== undefined ? { on_failed: payload.on_failed } : {}),
      ...(payload.on_failed_reasons !== undefined
        ? { on_failed_reasons: payload.on_failed_reasons }
        : {}),
      ...(payload.reject_reason !== undefined ? { reject_reason: payload.reject_reason } : {}),
      ...(payload.reject_remediation !== undefined
        ? { reject_remediation: payload.reject_remediation }
        : {}),
    };
  }

  public async handleSave(e?: Event): Promise<void> {
    e?.preventDefault();
    if (this.saving || !this.projectId) return;

    // R-A: Policy authoring requires `chain_authoring.enabled === true`; no legacy fallback.
    if (!this.canAuthorChain) {
      return;
    }

    // R1: Every mode or enable change on an existing policy (including legacy replacement
    // that changes mode or enabled) requires an explicit confirmation dialog before PATCH.
    if (this.policy) {
      const modeChanged = this.mode !== this.policy.mode;
      const enabledChanged = this.enabled !== this.policy.enabled;
      if (modeChanged || enabledChanged) {
        this.pendingSaveConfirm = {
          modeChanged,
          enabledChanged,
          fromMode: this.policy.mode,
          toMode: this.mode,
          fromEnabled: this.policy.enabled,
          toEnabled: this.enabled,
          replacingLegacy: this.replacingLegacy,
        };
        return;
      }
    }

    await this.executeSave();
  }

  private validateClientOverlap(): boolean {
    const portable = this.effectiveCapabilities.judgment_mapping?.portable_metrics ?? [];
    for (let i = 0; i < this.steps.length; i++) {
      const st = this.steps[i];
      if (st.role !== 'judgment' || !st.verdict_mapping?.floor) continue;
      const vm = st.verdict_mapping;
      const pDecl = portable.find((m) => m.name === vm.metric);
      const parsed = parseJudgmentSpec(st.system_one);
      const instMeta = parsed.boundInstance
        ? this.discoveredInstances.find((inst) => inst.name === parsed.boundInstance)
        : undefined;
      const nDecl = instMeta?.nativeMetrics?.find((m) => m.name === vm.metric);
      const domainMin = pDecl?.min ?? nDecl?.min;
      const domainMax = pDecl?.max ?? nDecl?.max;

      const overlap = computeMetricOverlap({
        metric: vm.metric,
        op: vm.op,
        threshold: vm.threshold,
        floor: vm.floor,
        domainMin,
        domainMax,
      });
      if (overlap.empty) {
        this.rowErrors = {
          [i]: {
            category: 'invalid_verdict_mapping',
            message: overlap.rangeLabel,
          },
        };
        this.verdictFieldErrors = {
          [i]: { floor: overlap.rangeLabel },
        };
        this.formError = `Step "${st.id || `#${i + 1}`}": ${overlap.rangeLabel}`;
        return false;
      }
    }
    return true;
  }

  private validateClientStepIds(): boolean {
    for (let i = 0; i < this.steps.length; i++) {
      const st = this.steps[i];
      const isJudgmentOff =
        (st.role === 'judgment' || st.dialect === 'system_one') && !this.systemOneEnabled;
      if (st.readonly || isJudgmentOff) continue;
      const err = validateStepId(st.id);
      if (err) {
        this.rowErrors = {
          [i]: {
            category: 'invalid_step_id',
            message: err,
          },
        };
        this.formError = `Step #${i + 1}: ${err}`;
        return false;
      }
    }
    return true;
  }

  private async executeSave(): Promise<void> {
    if (this.saving || !this.projectId || !this.canAuthorChain) return;

    this.pendingSaveConfirm = null;
    this.formError = null;
    this.onUncertainError = null;
    this.rowErrors = {};
    this.verdictFieldErrors = {};
    this.revisionConflict = null;

    if (!this.validateClientStepIds() || !this.validateClientOverlap()) {
      return;
    }

    this.saving = true;

    const isEdit = Boolean(this.policy);
    const payload = buildPolicyPayload({
      isEdit,
      existingRevision: this.policy?.revision,
      existingMode: this.policy?.mode,
      existingEnabled: this.policy?.enabled,
      existingScope: this.policy?.scope,
      name: this.name,
      description: this.description,
      enabled: this.enabled,
      mode: this.mode,
      surfaces: this.selectedSurfaces,
      allSenders: this.allSenders,
      senderAgentIds: this.senderAgentIds,
      recipientAgentIds: this.recipientAgentIds,
      steps: this.steps,
      onUncertain: this.hasAnyJudgmentStep ? this.onUncertain : undefined,
      onFailed: this.onFailed,
      onFailedReasons: this.onFailedReasons,
      rejectReason: this.rejectReason,
      rejectRemediation: this.rejectRemediation,
    });

    const url = isEdit
      ? `/api/v1/projects/${encodeURIComponent(this.projectId)}/message-policies/${encodeURIComponent(this.policy!.id)}`
      : `/api/v1/projects/${encodeURIComponent(this.projectId)}/message-policies`;

    try {
      const res = await apiFetch(url, {
        method: isEdit ? 'PATCH' : 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      });
      if (!this.isConnected) return;

      if (!res.ok) {
        const parsed = await parsePolicyApiError(res, `HTTP ${res.status}`);
        const mapped = mapPolicyErrorToUi(parsed, this.steps);
        if (mapped.isRevisionConflict) {
          this.revisionConflict = {
            message: mapped.bannerMessage,
            expected: mapped.conflictExpected,
            current: mapped.conflictCurrent,
          };
        } else {
          this.rowErrors = mapped.rowErrors;
          this.verdictFieldErrors = mapped.verdictFieldErrors;
          this.onUncertainError = mapped.onUncertainError ?? null;
          if (this.onUncertainError) {
            this.failureSectionExpanded = true;
          }
          this.formError = mapped.bannerMessage;
        }
        return;
      }

      const saved = (await res.json()) as MessagePolicy;
      if (!this.isConnected) return;
      this.dispatchEvent(
        new CustomEvent<{ policy: MessagePolicy }>('policy-saved', {
          detail: { policy: saved },
          bubbles: true,
          composed: true,
        })
      );
    } catch (err) {
      if (!this.isConnected) return;
      this.formError = err instanceof Error ? err.message : 'Failed to save message policy';
    } finally {
      if (this.isConnected) {
        this.saving = false;
      }
    }
  }

  private async handleReloadPolicy(): Promise<void> {
    if (!this.policy || !this.projectId || this.reloading) return;
    this.reloading = true;
    try {
      const res = await apiFetch(
        `/api/v1/projects/${encodeURIComponent(this.projectId)}/message-policies/${encodeURIComponent(this.policy.id)}`
      );
      if (!this.isConnected) return;
      if (!res.ok) {
        const parsed = await parsePolicyApiError(res, `HTTP ${res.status}`);
        this.formError = parsed.message;
        return;
      }
      const fresh = (await res.json()) as MessagePolicy;
      if (!this.isConnected) return;
      this.policy = fresh;
      this.syncFromPolicy();
      this.dispatchEvent(
        new CustomEvent<{ policy: MessagePolicy }>('policy-reloaded', {
          detail: { policy: fresh },
          bubbles: true,
          composed: true,
        })
      );
    } catch (err) {
      if (!this.isConnected) return;
      this.formError = err instanceof Error ? err.message : 'Failed to reload policy';
    } finally {
      if (this.isConnected) {
        this.reloading = false;
      }
    }
  }

  private handleCancel(): void {
    this.dispatchEvent(new CustomEvent('form-cancel', { bubbles: true, composed: true }));
  }

  private handleTestDraft(): void {
    this.dispatchEvent(
      new CustomEvent<{ spec: MessagePolicyInlineSpec }>('test-inline-policy', {
        detail: { spec: this.getInlineSpec() },
        bubbles: true,
        composed: true,
      })
    );
  }

  private renderSaveConfirmDialog() {
    const pending = this.pendingSaveConfirm;
    const effects: string[] = [];
    let title = 'Confirm policy change';
    let confirmVariant: 'primary' | 'warning' | 'danger' = 'warning';

    if (pending) {
      if (pending.modeChanged) {
        if (pending.toMode === 'enforce') {
          title = pending.replacingLegacy
            ? `Replace "${this.name}" with ENFORCE steps?`
            : `Switch "${this.name}" to ENFORCE?`;
          effects.push(
            'Matching agent sends will be REJECTED (HTTP 422) before they are stored or delivered. Senders will see the reject reason.'
          );
          confirmVariant = 'danger';
        } else {
          title = `Switch "${this.name}" to shadow?`;
          effects.push(
            'Matching agent sends will be recorded in shadow mode only and will not be rejected.'
          );
        }
      }
      if (pending.enabledChanged) {
        if (!pending.modeChanged) {
          title = pending.toEnabled ? `Enable "${this.name}"?` : `Disable "${this.name}"?`;
        }
        effects.push(
          pending.toEnabled
            ? 'This policy will resume evaluating matching agent sends.'
            : 'Disabling stops evaluation for this policy immediately.'
        );
      }
    }

    return html`
      <sl-dialog
        label=${title}
        ?open=${Boolean(pending)}
        data-form-confirm-dialog
        @sl-hide=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          if (!this.saving) {
            this.pendingSaveConfirm = null;
          }
        }}
      >
        <div style="display: flex; flex-direction: column; gap: 0.5rem;" data-form-confirm-body>
          ${effects.map((line) => html`<p style="margin: 0;">${line}</p>`)}
        </div>
        <div slot="footer" style="display: flex; justify-content: flex-end; gap: 0.5rem;">
          <sl-button
            size="small"
            variant="default"
            ?disabled=${this.saving}
            data-form-confirm-cancel
            @click=${() => {
              this.pendingSaveConfirm = null;
            }}
          >
            Cancel
          </sl-button>
          <sl-button
            size="small"
            variant=${confirmVariant}
            ?loading=${this.saving}
            data-form-confirm-submit
            @click=${() => void this.executeSave()}
          >
            Confirm &amp; Save
          </sl-button>
        </div>
      </sl-dialog>
    `;
  }

  private renderPresetBar(): TemplateResult {
    const selectedPreset = this.selectedPresetId
      ? (this.presets.find((p) => p.id === this.selectedPresetId) ?? null)
      : null;
    const eligible =
      selectedPreset && selectedPreset.requires_system_one
        ? this.eligibleInstancesForPreset(selectedPreset)
        : [];
    const showNoInstanceWarning = Boolean(
      selectedPreset?.requires_system_one &&
      (!this.canAuthorJudgment ||
        (this.discoveryAvailable && this.allowlistLoaded && eligible.length === 0))
    );
    const showChooseInstanceHint = Boolean(
      selectedPreset?.requires_system_one && this.canAuthorJudgment && eligible.length > 1
    );

    return html`
      <div class="section" data-preset-bar>
        <div class="section-header">
          <h3 class="section-title">Start from preset</h3>
        </div>
        <sl-select
          label="Start from preset"
          placeholder="Custom policy (blank)"
          clearable
          size="small"
          .value=${this.selectedPresetId}
          data-preset-select
          @sl-change=${(e: Event) => {
            const val = (e.target as HTMLInputElement).value ?? '';
            this.applyPreset(val);
          }}
          @sl-clear=${() => {
            this.selectedPresetId = '';
          }}
        >
          ${this.presets.map(
            (p) => html`
              <sl-option value=${p.id} data-preset-option=${p.id}>
                ${p.title} — ${p.summary}
              </sl-option>
            `
          )}
        </sl-select>
        ${selectedPreset
          ? html`<div class="help-text" data-preset-summary>${selectedPreset.summary}</div>`
          : nothing}
        ${showNoInstanceWarning
          ? html`
              <sl-alert variant="warning" open data-preset-no-instance-warning>
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                <div>
                  <strong>An enabled, allowlisted System One instance is required.</strong>
                  <div>
                    This preset uses a System One judgment step. Enable System One and allowlist an
                    eligible instance for this project before saving.
                  </div>
                </div>
              </sl-alert>
            `
          : nothing}
        ${showChooseInstanceHint
          ? html`
              <div class="help-text" data-preset-choose-instance-hint>
                Multiple eligible System One instances are available
                (${eligible.map((i) => i.name).join(', ')}). Select one in the judgment step below
                before saving.
              </div>
            `
          : nothing}
      </div>
    `;
  }

  override render() {
    const isEdit = Boolean(this.policy);

    // R-A: When `chain_authoring` is absent or disabled, policy authoring is unavailable
    // on this hub (no legacy fallback; read views stay).
    if (!this.canAuthorChain) {
      return html`
        <div class="form-root" data-policy-authoring-unavailable data-chain-authoring-unavailable>
          <sl-alert variant="warning" open>
            <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
            <div>
              <strong>Policy authoring is unavailable on this hub.</strong>
              <div>
                Policy authoring is disabled or not advertised by this hub. Existing policies remain
                viewable and can still be disabled or deleted from the policy list.
              </div>
            </div>
          </sl-alert>
          ${this.policy
            ? html`
                <div class="section">
                  <h3 class="section-title">Stored policy steps (read-only)</h3>
                  <scion-step-list-editor
                    heading="Steps"
                    .steps=${getPolicyStepsView(this.policy)}
                    .admittedDialects=${[{ dialect: 'cel', admitted: true, label: 'CEL' }]}
                    .readonly=${true}
                    .roles=${CHAIN_ROLE_BADGES}
                    .renderers=${this.stepRenderers}
                  ></scion-step-list-editor>
                </div>
              `
            : nothing}
          <div class="form-footer">
            <div class="footer-actions">
              <sl-button
                size="small"
                variant="default"
                data-form-cancel
                @click=${() => this.handleCancel()}
              >
                Close
              </sl-button>
            </div>
          </div>
        </div>
      `;
    }

    const unsupportedSurfaces = this.storedSurfacesNotAdmitted;

    return html`
      <form class="form-root" @submit=${(e: Event) => void this.handleSave(e)} data-policy-form>
        ${this.replacingLegacy
          ? html`
              <sl-alert variant="warning" open data-replace-legacy-notice>
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                <div>
                  <strong>Replacing legacy-format policy in place.</strong>
                  <div>
                    Legacy-format policies still present at the cleanup upgrade will be deleted.
                    Author a complete steps rule below to replace this policy in place — no rules
                    have been prefilled from the legacy policy.
                  </div>
                </div>
              </sl-alert>
            `
          : nothing}
        ${this.storedModeNotAdmitted || unsupportedSurfaces.length > 0
          ? html`
              <sl-alert variant="warning" open data-chain-scope-not-admitted-banner>
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                <div>
                  <strong>Stored policy scope is not admitted on this hub.</strong>
                  <div>
                    ${this.storedModeNotAdmitted
                      ? `Stored mode "${this.mode}" is not currently admitted on this hub. `
                      : ''}
                    ${unsupportedSurfaces.length > 0
                      ? `Stored surfaces (${unsupportedSurfaces.join(', ')}) are not currently admitted on this hub. `
                      : ''}
                    Stored values are preserved unchanged unless you explicitly modify them.
                  </div>
                </div>
              </sl-alert>
            `
          : nothing}
        ${this.revisionConflict
          ? html`
              <sl-alert variant="warning" open data-revision-conflict-banner>
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                <div>
                  <strong>Changed elsewhere — reload and re-apply.</strong>
                  <div>${this.revisionConflict.message}</div>
                  ${this.revisionConflict.expected !== undefined &&
                  this.revisionConflict.current !== undefined
                    ? html`<div class="help-text">
                        Expected revision ${this.revisionConflict.expected}, current revision
                        ${this.revisionConflict.current}.
                      </div>`
                    : nothing}
                </div>
                <div class="conflict-actions">
                  <sl-button
                    size="small"
                    variant="warning"
                    ?loading=${this.reloading}
                    data-reload-policy
                    @click=${() => void this.handleReloadPolicy()}
                  >
                    <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                    Reload latest
                  </sl-button>
                </div>
              </sl-alert>
            `
          : nothing}
        ${this.formError
          ? html`
              <sl-alert variant="danger" open data-form-error>
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                ${this.formError}
              </sl-alert>
            `
          : nothing}
        ${!isEdit && this.presets.length > 0 ? this.renderPresetBar() : nothing}

        <div class="section">
          <div class="section-header">
            <h3 class="section-title">General</h3>
          </div>

          <div class="field-grid">
            <sl-input
              label="Policy name"
              placeholder="e.g. no-prose-choices"
              required
              .value=${this.name}
              data-input-name
              @sl-input=${(e: Event) => {
                this.name = (e.target as HTMLInputElement).value;
              }}
            ></sl-input>

            <sl-input
              label="Description (optional)"
              placeholder="Short operator summary"
              .value=${this.description}
              data-input-description
              @sl-input=${(e: Event) => {
                this.description = (e.target as HTMLInputElement).value;
              }}
            ></sl-input>
          </div>

          <div class="field-grid">
            <sl-radio-group
              label="Mode"
              size="small"
              .value=${this.mode}
              data-input-mode
              @sl-change=${(e: Event) => {
                this.mode = (e.target as HTMLInputElement).value as MessagePolicyMode;
              }}
            >
              ${this.offeredModes.map(
                (m) =>
                  html`<sl-radio-button value=${m} data-mode-option=${m}>
                    ${m === 'shadow' ? 'Shadow (record only)' : 'Enforce (reject 422)'}
                  </sl-radio-button>`
              )}
            </sl-radio-group>

            <div>
              <span class="field-label">Status</span>
              <sl-checkbox
                ?checked=${this.enabled}
                data-input-enabled
                @sl-change=${(e: Event) => {
                  this.enabled = (e.target as HTMLInputElement).checked;
                }}
              >
                Enabled
              </sl-checkbox>
            </div>
          </div>
        </div>

        <div class="section">
          <h3 class="section-title">Scope</h3>

          <div>
            <span class="field-label">Surfaces</span>
            <div class="checkbox-group" data-surface-options>
              ${this.offeredSurfaces.map(
                (s) => html`
                  <sl-checkbox
                    ?checked=${this.selectedSurfaces.includes(s)}
                    data-surface-checkbox=${s}
                    @sl-change=${(e: Event) => {
                      this.toggleSurface(s, (e.target as HTMLInputElement).checked);
                    }}
                  >
                    ${formatSurfaceLabel(s)}
                  </sl-checkbox>
                `
              )}
            </div>
            <p class="help-text">
              Only server-admitted surfaces for this policy format are offered. Group posts,
              group-set fan-out, and mention fan-out are never chain-authorable.
            </p>
          </div>

          <div>
            <span class="field-label">Senders</span>
            <sl-checkbox
              ?checked=${this.allSenders}
              data-input-all-senders
              @sl-change=${(e: Event) => {
                this.allSenders = (e.target as HTMLInputElement).checked;
              }}
            >
              All project agents
            </sl-checkbox>
            ${!this.allSenders
              ? html`
                  <sl-select
                    size="small"
                    label="Specific sender agents"
                    multiple
                    clearable
                    hoist
                    .value=${this.senderAgentIds}
                    data-input-sender-agents
                    @sl-change=${(e: Event) => {
                      const val = (e.target as unknown as { value: string | string[] }).value;
                      this.senderAgentIds = Array.isArray(val) ? val : val ? [val] : [];
                    }}
                  >
                    ${this.agents.map(
                      (a) => html`<sl-option value=${a.id}>${a.name} (${a.id})</sl-option>`
                    )}
                  </sl-select>
                `
              : nothing}
          </div>

          ${hasAgentRecipientSurface(this.selectedSurfaces)
            ? (() => {
                const knownIds = new Set(this.agents.map((a) => a.id));
                const unknownIds = this.recipientAgentIds.filter((id) => !knownIds.has(id));
                return html`
                  <div>
                    <sl-select
                      size="small"
                      label="Specific recipient agents (optional)"
                      placeholder="All recipient agents"
                      multiple
                      clearable
                      hoist
                      .value=${this.recipientAgentIds}
                      data-input-recipient-agents
                      @sl-change=${(e: Event) => {
                        const val = (e.target as unknown as { value: string | string[] }).value;
                        this.recipientAgentIds = Array.isArray(val) ? val : val ? [val] : [];
                      }}
                    >
                      ${this.agents.map(
                        (a) => html`<sl-option value=${a.id}>${a.name} (${a.id})</sl-option>`
                      )}
                      ${unknownIds.map(
                        (id) =>
                          html`<sl-option value=${id} data-unknown-recipient-agent=${id}
                            >unknown agent ${id}</sl-option
                          >`
                      )}
                    </sl-select>
                  </div>
                `;
              })()
            : nothing}
        </div>

        <div class="section">
          <div class="section-header">
            <h3 class="section-title">Policy steps</h3>
            ${this.canAuthorJudgment && this.maxJudgmentSteps > 0
              ? html`
                  <span class="help-text" data-judgment-cap-counter>
                    ${`${Math.max(0, this.maxJudgmentSteps - this.judgmentStepCount)} of ${this.maxJudgmentSteps} allowed judgment steps remaining`}
                  </span>
                `
              : nothing}
          </div>

          ${this.canAuthorJudgment && this.allowlistLoaded && this.allowlistedInstances.length === 0
            ? html`
                <sl-alert variant="warning" open data-no-providers-allowed-notice>
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  <div>
                    <strong>No providers allowed for this project.</strong>
                    A project owner must allowlist at least one enabled System One instance before
                    judgment steps can be evaluated.
                  </div>
                </sl-alert>
              `
            : nothing}
          ${this.judgmentStepCount >= 2
            ? html`
                <sl-alert variant="warning" open data-two-judgment-time-warning>
                  <sl-icon slot="icon" name="clock"></sl-icon>
                  <div>
                    Judgment steps in this policy run one after another within a shared 1.5 s
                    budget; later steps may time out and follow the failure setting.
                  </div>
                </sl-alert>
              `
            : nothing}
          <p class="help-text">Steps run top to bottom. Validation runs on Save only.</p>
          <scion-step-list-editor
            data-chain-step-editor
            heading="Steps"
            addLabel="Add step"
            emptyText="Add at least one violation step."
            ordinalTopRow
            hideRoleBadge
            .steps=${this.steps}
            .admittedDialects=${this.admittedDialects}
            .rowErrors=${this.rowErrors}
            .maxSteps=${this.effectiveMaxSteps}
            .roles=${CHAIN_ROLE_BADGES}
            .renderers=${this.stepRenderers}
            .rowSlots=${this.stepSlotRenderers}
            .createStep=${() => this.makeDefaultStep()}
            @steps-changed=${(e: CustomEvent<{ steps: MessagePolicyStep[] }>) => {
              const defaultCelRole = this.admittedChainRoles.includes('violation')
                ? 'violation'
                : (this.admittedChainRoles[0] ?? 'violation');
              this.steps = reconcileChainStepChanges(
                this.steps,
                e.detail.steps,
                this.maxJudgmentSteps,
                {
                  syncRoleOnDialectChange: true,
                  canAuthorJudgment: this.canAuthorJudgment,
                  defaultCelRole,
                }
              );
              this.verdictFieldErrors = {};
            }}
          ></scion-step-list-editor>
        </div>

        <div class="section" data-failure-section>
          <button
            type="button"
            class="section-toggle"
            aria-expanded=${String(this.failureSectionExpanded)}
            data-failure-section-toggle
            @click=${() => {
              this.failureSectionExpanded = !this.failureSectionExpanded;
            }}
          >
            <sl-icon
              name=${this.failureSectionExpanded ? 'chevron-down' : 'chevron-right'}
            ></sl-icon>
            <h3 class="section-title">Failure &amp; rejection handling</h3>
          </button>

          ${this.failureSectionExpanded
            ? html`
                <div
                  data-failure-section-body
                  style="display: flex; flex-direction: column; gap: 0.75rem;"
                >
                  ${this.hasAnyJudgmentStep
                    ? html`
                        <div>
                          <sl-radio-group
                            label="On uncertain judgment (required)"
                            size="small"
                            .value=${this.onUncertain}
                            data-input-on-uncertain
                            @sl-change=${(e: Event) => {
                              this.onUncertain = (e.target as HTMLInputElement)
                                .value as MessagePolicyOutcome;
                            }}
                          >
                            <sl-radio-button value="admit">Admit</sl-radio-button>
                            <sl-radio-button value="reject">Reject</sl-radio-button>
                          </sl-radio-group>
                          <p class="help-text">
                            Applies when a judgment abstains, ties, or a verdict_mapping metric is
                            unavailable, not applicable, or below floor.
                          </p>
                          ${this.onUncertainError
                            ? html`
                                <div class="inline-error" role="alert" data-on-uncertain-error>
                                  ${this.onUncertainError}
                                </div>
                              `
                            : nothing}
                        </div>
                      `
                    : nothing}

                  <sl-radio-group
                    label="On technical failure"
                    size="small"
                    .value=${this.onFailed}
                    data-input-on-failed
                    @sl-change=${(e: Event) => {
                      this.onFailed = (e.target as HTMLInputElement).value as MessagePolicyOutcome;
                    }}
                  >
                    <sl-radio-button value="reject">Reject</sl-radio-button>
                    <sl-radio-button value="admit">Admit</sl-radio-button>
                  </sl-radio-group>

                  <div>
                    <div class="section-header" style="margin-bottom: 0.375rem;">
                      <span class="field-label" style="margin: 0;"
                        >Per-reason failure overrides</span
                      >
                      <sl-button
                        size="small"
                        variant="default"
                        data-add-failed-reason
                        @click=${() => {
                          this.onFailedReasons = [
                            ...this.onFailedReasons,
                            { reason: 'timeout', outcome: 'admit' },
                          ];
                        }}
                      >
                        <sl-icon slot="prefix" name="plus-lg"></sl-icon>
                        Add override
                      </sl-button>
                    </div>
                    ${this.onFailedReasons.map((ov, idx) => {
                      const selectableReasons = this.hasAnyJudgmentStep
                        ? KNOWN_SYSTEM_ONE_FAILURE_REASONS
                        : KNOWN_CEL_FAILURE_REASONS;
                      // Preserve any already-stored legacy reason (e.g. `chain_disabled`) on its
                      // existing row so it renders and round-trips untouched on save without being
                      // offered for new selections. Lock outcome edits on retired keys because R-F
                      // rejects value changes (only keeping unchanged or removing is allowed).
                      const isRetiredReason = Boolean(
                        ov.reason && !selectableReasons.includes(ov.reason)
                      );
                      const rowReasons = isRetiredReason
                        ? [ov.reason, ...selectableReasons]
                        : selectableReasons;
                      return html`
                        <div class="override-row" data-failed-reason-row=${idx}>
                          <sl-select
                            size="small"
                            label="Failure reason"
                            hoist
                            .value=${ov.reason}
                            help-text=${isRetiredReason
                              ? 'Retired reason; keep unchanged or remove.'
                              : ''}
                            @sl-change=${(e: Event) => {
                              const next = [...this.onFailedReasons];
                              next[idx] = { ...ov, reason: (e.target as HTMLSelectElement).value };
                              this.onFailedReasons = next;
                            }}
                          >
                            ${rowReasons.map((r) => html`<sl-option value=${r}>${r}</sl-option>`)}
                          </sl-select>
                          <sl-select
                            size="small"
                            label="Outcome"
                            hoist
                            ?disabled=${isRetiredReason}
                            .value=${ov.outcome}
                            @sl-change=${(e: Event) => {
                              if (isRetiredReason) return;
                              const next = [...this.onFailedReasons];
                              next[idx] = {
                                ...ov,
                                outcome: (e.target as HTMLSelectElement)
                                  .value as MessagePolicyOutcome,
                              };
                              this.onFailedReasons = next;
                            }}
                          >
                            <sl-option value="reject">reject</sl-option>
                            <sl-option value="admit">admit</sl-option>
                          </sl-select>
                          <sl-icon-button
                            name="trash"
                            label="Remove override"
                            @click=${() => {
                              this.onFailedReasons = this.onFailedReasons.filter(
                                (_, i) => i !== idx
                              );
                            }}
                          ></sl-icon-button>
                        </div>
                      `;
                    })}
                  </div>

                  <div class="field-grid">
                    <sl-input
                      label="Reject reason (optional)"
                      placeholder="Shown to sender when rejected"
                      .value=${this.rejectReason}
                      data-input-reject-reason
                      @sl-input=${(e: Event) => {
                        this.rejectReason = (e.target as HTMLInputElement).value;
                      }}
                    ></sl-input>

                    <sl-input
                      label="Reject remediation (optional)"
                      placeholder="How the sender can fix the message"
                      .value=${this.rejectRemediation}
                      data-input-reject-remediation
                      @sl-input=${(e: Event) => {
                        this.rejectRemediation = (e.target as HTMLInputElement).value;
                      }}
                    ></sl-input>
                  </div>
                </div>
              `
            : nothing}
        </div>

        <div class="form-footer">
          <sl-button
            size="small"
            variant="default"
            data-test-draft
            @click=${() => this.handleTestDraft()}
          >
            <sl-icon slot="prefix" name="play-circle"></sl-icon>
            Test draft (synthetic)
          </sl-button>

          <div class="footer-actions">
            <sl-button
              size="small"
              variant="default"
              data-form-cancel
              @click=${() => this.handleCancel()}
            >
              Cancel
            </sl-button>
            <sl-button
              size="small"
              variant="primary"
              type="submit"
              ?loading=${this.saving}
              data-form-save
            >
              ${isEdit
                ? this.replacingLegacy
                  ? 'Replace with steps'
                  : 'Save changes'
                : 'Create policy'}
            </sl-button>
          </div>
        </div>
      </form>
      ${this.renderSaveConfirmDialog()}
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-message-policy-form': ScionMessagePolicyForm;
  }
}
