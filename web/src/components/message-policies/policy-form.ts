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
 * Create / edit form for Message Policies (U2: legacy CEL + ordered CEL chain editor).
 *
 * - Reuses shared Base A `<scion-step-list-editor>` for ordered chains (`steps[]`).
 * - Admission-aware: chain surfaces, modes, roles, and dialects come strictly from
 *   `chainCapabilities` (never inferred from `hub.message_policy_chains`).
 * - Supports one-way PATCH conversion from legacy CEL -> ordered chain (explicitly
 *   labelled in the UI).
 * - Sends `expected_revision` on every PATCH and handles `409 revision_conflict`
 *   with a conflict banner + reload button.
 * - Maps `400 invalid_rule` line/column and P3 `422 details.step/role` to the
 *   exact row or legacy CEL textarea.
 * - Validates on Save only (no debounced `/test` calls while typing).
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import { apiFetch } from '../../client/api.js';
import '../shared/step-list-editor.js';
import type {
  StepBodyRenderContext,
  StepDialectAdmission,
  StepDialectRenderers,
  StepListStep,
  StepRoleBadge,
  StepRowError,
} from '../shared/step-list-editor.js';
import {
  DISABLED_CHAIN_CAPABILITIES,
  NEVER_CHAIN_AUTHORABLE_SURFACES,
  sanitizeChainAuthoringCapabilities,
  type ChainAuthoringCapabilities,
} from './capabilities.js';
import {
  KNOWN_CEL_FAILURE_REASONS,
  KNOWN_ENFORCED_SURFACES,
  formatSurfaceLabel,
  getPolicyStepsView,
  hasSystemOneRule,
  isAuthoredChainPolicy,
  parsePolicyApiError,
  type CoverageInfo,
  type CreateMessagePolicyRequest,
  type MessagePolicy,
  type MessagePolicyInlineSpec,
  type MessagePolicyMode,
  type MessagePolicyOutcome,
  type MessagePolicyScope,
  type MessagePolicyStep,
  type MessagePolicyStepRole,
  type PatchMessagePolicyRequest,
  type ProjectAgentSummary,
  type StructuredPolicyError,
} from './types.js';

type AuthoringFormat = 'legacy' | 'chain';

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
  converting: boolean;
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

function scopesEqual(a: MessagePolicyScope, b: MessagePolicyScope): boolean {
  if (!stringArraysEqual(a.surfaces, b.surfaces)) return false;
  const aAll = Boolean(a.sender?.all_agents || !a.sender?.agent_ids?.length);
  const bAll = Boolean(b.sender?.all_agents || !b.sender?.agent_ids?.length);
  if (aAll !== bAll) return false;
  if (!aAll && !stringArraysEqual(a.sender?.agent_ids, b.sender?.agent_ids)) return false;
  if (!stringArraysEqual(a.recipient?.kinds, b.recipient?.kinds)) return false;
  if (!stringArraysEqual(a.recipient?.agent_ids, b.recipient?.agent_ids)) return false;
  return true;
}

const CHAIN_ROLE_BADGES: Record<string, StepRoleBadge> = {
  guard: { label: 'GUARD', variant: 'primary' },
  violation: { label: 'VIOLATION', variant: 'danger' },
  judgment: { label: 'JUDGMENT', variant: 'warning' },
};

const RECIPIENT_KIND_OPTIONS = ['user', 'conversation', 'agent'] as const;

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

/**
 * Pure helper exported for unit testing: builds a `CreateMessagePolicyRequest`
 * or `PatchMessagePolicyRequest` from form state.
 */
export function buildPolicyPayload(input: {
  isEdit: boolean;
  existingRevision?: number | undefined;
  existingMode?: string | undefined;
  existingEnabled?: boolean | undefined;
  existingScope?: MessagePolicyScope | undefined;
  format: AuthoringFormat;
  name: string;
  description: string;
  enabled: boolean;
  mode: MessagePolicyMode;
  surfaces: string[];
  allSenders: boolean;
  senderAgentIds: string[];
  recipientKinds: string[];
  recipientAgentIds: string[];
  violationRule: string;
  steps: MessagePolicyStep[];
  onFailed: MessagePolicyOutcome;
  onFailedReasons: FailedReasonOverride[];
  rejectReason: string;
  rejectRemediation: string;
}): CreateMessagePolicyRequest | PatchMessagePolicyRequest {
  const scope: MessagePolicyScope = {
    surfaces: [...input.surfaces],
    sender: input.allSenders
      ? { all_agents: true }
      : { all_agents: false, agent_ids: [...input.senderAgentIds] },
    recipient: {
      ...(input.recipientKinds.length > 0 ? { kinds: [...input.recipientKinds] } : {}),
      ...(input.recipientAgentIds.length > 0 ? { agent_ids: [...input.recipientAgentIds] } : {}),
    },
  };

  const reasonMap: Record<string, MessagePolicyOutcome> = {};
  for (const ov of input.onFailedReasons) {
    if (ov.reason.trim()) {
      reasonMap[ov.reason.trim()] = ov.outcome;
    }
  }

  const includeMode =
    !input.isEdit || input.existingMode === undefined || input.mode !== input.existingMode;
  const includeEnabled =
    !input.isEdit || input.existingEnabled === undefined || input.enabled !== input.existingEnabled;
  const includeScope =
    !input.isEdit || input.existingScope === undefined || !scopesEqual(scope, input.existingScope);

  if (input.isEdit) {
    const patchBase: PatchMessagePolicyRequest = {
      name: input.name.trim(),
      description: input.description.trim(),
      ...(includeEnabled ? { enabled: input.enabled } : {}),
      ...(includeMode ? { mode: input.mode } : {}),
      ...(includeScope ? { scope } : {}),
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
    if (input.format === 'chain') {
      const cleanSteps: MessagePolicyStep[] = input.steps.map((s) => ({
        id: s.id.trim(),
        role: s.role,
        dialect: s.dialect,
        ...(s.expr !== undefined ? { expr: s.expr } : {}),
        ...(s.reason?.trim() ? { reason: s.reason.trim() } : {}),
        ...(s.remediation?.trim() ? { remediation: s.remediation.trim() } : {}),
      }));
      return {
        ...patchBase,
        steps: cleanSteps,
      };
    }
    return {
      ...patchBase,
      violation_rule: input.violationRule,
    };
  }

  const createBase: CreateMessagePolicyRequest = {
    name: input.name.trim(),
    description: input.description.trim(),
    enabled: input.enabled,
    mode: input.mode,
    scope,
    on_failed: input.onFailed,
    ...(Object.keys(reasonMap).length > 0 ? { on_failed_reasons: reasonMap } : {}),
    reject_reason: input.rejectReason.trim(),
    reject_remediation: input.rejectRemediation.trim(),
  };

  if (input.format === 'chain') {
    const cleanSteps: MessagePolicyStep[] = input.steps.map((s) => ({
      id: s.id.trim(),
      role: s.role,
      dialect: s.dialect,
      ...(s.expr !== undefined ? { expr: s.expr } : {}),
      ...(s.reason?.trim() ? { reason: s.reason.trim() } : {}),
      ...(s.remediation?.trim() ? { remediation: s.remediation.trim() } : {}),
    }));
    return {
      ...createBase,
      steps: cleanSteps,
    };
  }

  return {
    ...createBase,
    violation_rule: input.violationRule,
  };
}

/**
 * Pure helper exported for unit testing: maps a `StructuredPolicyError` to
 * row-level errors (for Base A), legacy rule error, conflict state, or banner.
 */
export function mapPolicyErrorToUi(
  err: StructuredPolicyError,
  steps: readonly MessagePolicyStep[],
  format: AuthoringFormat
): {
  isRevisionConflict: boolean;
  conflictExpected?: number | undefined;
  conflictCurrent?: number | undefined;
  rowErrors: Record<number, StepRowError>;
  legacyRuleError: StepRowError | null;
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
      legacyRuleError: null,
      bannerMessage: err.message,
    };
  }

  const rowErrors: Record<number, StepRowError> = {};
  let legacyRuleError: StepRowError | null = null;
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
      legacyRuleError: null,
      bannerMessage: `Step "${details.step}"${roleLabel}: ${err.message}`,
    };
  }

  // 2. 400 validation / invalid_rule targeting steps[N].*
  const stepFieldMatch = details?.field?.match(/^steps\[(\d+)\](?:\.(.+))?$/);
  if (stepFieldMatch) {
    const idx = Number.parseInt(stepFieldMatch[1], 10);
    if (Number.isInteger(idx) && idx >= 0) {
      const cat = details?.category || err.code || undefined;
      rowErrors[idx] = {
        ...(details?.line !== undefined ? { line: details.line } : {}),
        ...(details?.column !== undefined ? { column: details.column } : {}),
        ...(cat ? { category: cat } : {}),
        message: err.message,
      };
    }
  } else if (
    format === 'legacy' &&
    (err.code === 'invalid_rule' || details?.field === 'violation_rule')
  ) {
    const cat = details?.category || err.code || undefined;
    legacyRuleError = {
      ...(details?.line !== undefined ? { line: details.line } : {}),
      ...(details?.column !== undefined ? { column: details.column } : {}),
      ...(cat ? { category: cat } : {}),
      message: err.message,
    };
  }

  return {
    isRevisionConflict: false,
    rowErrors,
    legacyRuleError,
    bannerMessage: err.message,
  };
}

@customElement('scion-message-policy-form')
export class ScionMessagePolicyForm extends LitElement {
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

  @state() private format: AuthoringFormat = 'chain';
  @state() private convertingFromLegacy = false;
  @state() private showLegacyChainPreview = false;
  @state() private showFieldsRef = false;

  @state() private name = '';
  @state() private description = '';
  @state() private enabled = true;
  @state() private mode: MessagePolicyMode = 'enforce';
  @state() private selectedSurfaces: string[] = [];
  @state() private allSenders = true;
  @state() private senderAgentIds: string[] = [];
  @state() private recipientKinds: string[] = [];
  @state() private recipientAgentIds: string[] = [];

  @state() private violationRule = '';
  @state() private steps: MessagePolicyStep[] = [];
  @state() private onFailed: MessagePolicyOutcome = 'reject';
  @state() private onFailedReasons: FailedReasonOverride[] = [];
  @state() private rejectReason = '';
  @state() private rejectRemediation = '';

  @state() private saving = false;
  @state() private reloading = false;
  @state() private formError: string | null = null;
  @state() private conversionNote: string | null = null;
  @state() private rowErrors: Record<number, StepRowError> = {};
  @state() private legacyRuleError: StepRowError | null = null;
  @state() private revisionConflict: {
    message: string;
    expected?: number | undefined;
    current?: number | undefined;
  } | null = null;
  @state() private pendingSaveConfirm: PendingSaveConfirm | null = null;

  private stepCounter = 1;
  private initializedForId: string | null | undefined = undefined;

  static override styles = css`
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

    .cel-textarea {
      width: 100%;
      box-sizing: border-box;
      min-height: 4.5rem;
      padding: 0.5rem 0.625rem;
      font-family: var(--scion-font-mono);
      font-size: 0.8125rem;
      line-height: 1.45;
      color: var(--scion-text);
      background: var(--scion-surface);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
      resize: vertical;
    }

    .cel-textarea.has-error {
      border-color: var(--sl-color-danger-500);
    }

    .cel-textarea:focus {
      outline: 2px solid var(--scion-border-active);
      outline-offset: 1px;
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

    .step-meta-row {
      display: grid;
      grid-template-columns: 160px 1fr;
      gap: 0.5rem;
      align-items: end;
    }

    .step-role-meaning {
      font-size: 0.75rem;
      color: var(--scion-text-muted);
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

  private get admittedDialects(): StepDialectAdmission[] {
    const hasCel = this.effectiveCapabilities.step_kinds.some(
      (pair) => pair.dialect === 'cel' && (pair.role === 'guard' || pair.role === 'violation')
    );
    return hasCel ? [{ dialect: 'cel', admitted: true, label: 'CEL' }] : [];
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

  private get legacySurfaces(): readonly string[] {
    const raw =
      this.coverage?.enforced_surfaces && this.coverage.enforced_surfaces.length > 0
        ? this.coverage.enforced_surfaces
        : KNOWN_ENFORCED_SURFACES;
    return raw.filter((s) => !NEVER_CHAIN_AUTHORABLE_SURFACES.has(s));
  }

  private get offeredSurfaces(): readonly string[] {
    return this.format === 'chain' ? this.admittedChainSurfaces : this.legacySurfaces;
  }

  private get offeredModes(): readonly MessagePolicyMode[] {
    return this.format === 'chain' ? this.admittedChainModes : (['shadow', 'enforce'] as const);
  }

  private get defaultChainMode(): MessagePolicyMode {
    // O1: always prefer shadow when admitted, independent of CAP modes list order.
    if (this.admittedChainModes.includes('shadow')) {
      return 'shadow';
    }
    return this.admittedChainModes[0] ?? 'enforce';
  }

  private get storedModeNotAdmitted(): boolean {
    return Boolean(
      this.policy &&
      this.format === 'chain' &&
      !this.convertingFromLegacy &&
      !this.admittedChainModes.includes(this.mode)
    );
  }

  private get storedSurfacesNotAdmitted(): string[] {
    if (!this.policy || this.format !== 'chain' || this.convertingFromLegacy) {
      return [];
    }
    const admitted = new Set(this.admittedChainSurfaces);
    return this.selectedSurfaces.filter((s) => !admitted.has(s));
  }

  override connectedCallback(): void {
    super.connectedCallback();
    this.syncFromPolicy();
  }

  override willUpdate(changed: Map<string, unknown>): void {
    if (changed.has('policy')) {
      const nextKey = this.policy ? `${this.policy.id}:${this.policy.revision}` : null;
      if (nextKey !== this.initializedForId) {
        this.syncFromPolicy();
      }
    }
    // Never silently clamp an existing stored policy when capabilities change (R1).
    if (changed.has('chainCapabilities') && !this.policy && this.format === 'chain') {
      this.clampNewChainFieldsToCapabilities();
    }
  }

  private syncFromPolicy(): void {
    const p = this.policy;
    this.initializedForId = p ? `${p.id}:${p.revision}` : null;
    this.formError = null;
    this.conversionNote = null;
    this.rowErrors = {};
    this.legacyRuleError = null;
    this.revisionConflict = null;
    this.pendingSaveConfirm = null;
    this.convertingFromLegacy = false;
    this.showLegacyChainPreview = false;

    if (!p) {
      this.format = this.canAuthorChain ? 'chain' : 'legacy';
      this.name = '';
      this.description = '';
      this.enabled = true;
      this.mode = this.format === 'chain' ? this.defaultChainMode : 'shadow';
      this.selectedSurfaces = this.offeredSurfaces.length > 0 ? [this.offeredSurfaces[0]] : [];
      this.allSenders = true;
      this.senderAgentIds = [];
      this.recipientKinds = [];
      this.recipientAgentIds = [];
      this.violationRule = '';
      this.steps = [this.makeDefaultStep('violation', 'violation')];
      this.onFailed = 'reject';
      this.onFailedReasons = [];
      this.rejectReason = '';
      this.rejectRemediation = '';
      return;
    }

    const isChain = isAuthoredChainPolicy(p);
    this.format = isChain ? 'chain' : 'legacy';
    this.name = p.name;
    this.description = p.description ?? '';
    this.enabled = p.enabled;
    this.mode = p.mode === 'enforce' ? 'enforce' : 'shadow';
    this.selectedSurfaces = [...(p.scope?.surfaces ?? [])];
    this.allSenders = p.scope?.sender?.all_agents || !p.scope?.sender?.agent_ids?.length;
    this.senderAgentIds = [...(p.scope?.sender?.agent_ids ?? [])];
    this.recipientKinds = [...(p.scope?.recipient?.kinds ?? [])];
    this.recipientAgentIds = [...(p.scope?.recipient?.agent_ids ?? [])];
    this.violationRule = p.violation_rule ?? '';
    this.steps = isChain
      ? (p.steps ?? []).map((s) => ({ ...s }))
      : getPolicyStepsView(p).map((s) => ({ ...s }));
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
    const id = preferredId ?? `${role}_${this.stepCounter++}`;
    return {
      id,
      role,
      dialect: 'cel',
      expr: '',
    };
  }

  private handleSwitchFormat(next: AuthoringFormat): void {
    if (this.policy) return; // Edit format only switches via explicit Convert button
    this.format = next;
    this.formError = null;
    this.rowErrors = {};
    this.legacyRuleError = null;
    if (next === 'chain') {
      this.mode = this.defaultChainMode;
      this.clampNewChainFieldsToCapabilities();
      if (this.steps.length === 0) {
        this.steps = [this.makeDefaultStep('violation', 'violation')];
      }
    }
  }

  private handleConvertLegacyToChain(): void {
    if (!this.policy || isAuthoredChainPolicy(this.policy) || !this.canAuthorChain) return;

    const adjustments: string[] = [];
    const admittedModes = this.admittedChainModes;
    if (admittedModes.length > 0 && !admittedModes.includes(this.mode)) {
      adjustments.push(`mode adjusted from "${this.mode}" to "${admittedModes[0]}"`);
      this.mode = admittedModes[0];
    }
    const admittedSurfaces = new Set(this.admittedChainSurfaces);
    const droppedSurfaces = this.selectedSurfaces.filter((s) => !admittedSurfaces.has(s));
    if (droppedSurfaces.length > 0) {
      const kept = this.selectedSurfaces.filter((s) => admittedSurfaces.has(s));
      this.selectedSurfaces =
        kept.length > 0
          ? kept
          : this.admittedChainSurfaces.length > 0
            ? [this.admittedChainSurfaces[0]]
            : [];
      adjustments.push(`unsupported chain surfaces removed: ${droppedSurfaces.join(', ')}`);
    }

    this.steps = [
      {
        id: 'violation',
        role: 'violation',
        dialect: 'cel',
        expr: this.violationRule,
      },
    ];
    this.format = 'chain';
    this.convertingFromLegacy = true;
    this.formError = null;
    this.rowErrors = {};
    this.legacyRuleError = null;
    this.conversionNote =
      adjustments.length > 0
        ? `One-way conversion prepared (${adjustments.join('; ')}). Save to convert this legacy policy into an ordered chain.`
        : 'One-way conversion prepared. Save to convert this legacy policy into an ordered chain.';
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

  private toggleRecipientKind(kind: string, checked: boolean): void {
    if (checked) {
      if (!this.recipientKinds.includes(kind)) {
        this.recipientKinds = [...this.recipientKinds, kind];
      }
    } else {
      this.recipientKinds = this.recipientKinds.filter((k) => k !== kind);
    }
  }

  private get stepRenderers(): StepDialectRenderers<StepListStep> {
    return {
      cel: (ctx: StepBodyRenderContext<StepListStep>) => {
        const step = ctx.step as MessagePolicyStep;
        const admittedRoles = this.admittedChainRoles;
        const roleHelp =
          step.role === 'guard'
            ? 'Guard: false → skip this policy (does not reject)'
            : 'Violation: true → reject message';
        const hasErr = Boolean(this.rowErrors[ctx.index]);

        return html`
          <div class="step-body" data-chain-step-body=${ctx.index}>
            <div class="step-meta-row">
              <sl-select
                size="small"
                label="Role"
                hoist
                ?disabled=${ctx.readonly}
                .value=${step.role}
                data-step-role-select=${ctx.index}
                @sl-change=${(e: Event) => {
                  const sel = e.target as HTMLSelectElement;
                  const role = sel.value as MessagePolicyStepRole;
                  ctx.onChange({ ...step, role });
                }}
              >
                ${admittedRoles.map(
                  (r) =>
                    html`<sl-option value=${r}>${r === 'guard' ? 'Guard' : 'Violation'}</sl-option>`
                )}
              </sl-select>
              <sl-input
                size="small"
                label="Step ID"
                placeholder="e.g. check_body"
                ?disabled=${ctx.readonly}
                .value=${step.id}
                data-step-id-input=${ctx.index}
                @sl-input=${(e: Event) => {
                  const inp = e.target as HTMLInputElement;
                  const nextStep: MessagePolicyStep = { ...step, id: inp.value };
                  ctx.onChange(nextStep);
                }}
              ></sl-input>
            </div>
            <div class="step-role-meaning">${roleHelp}</div>
            <div>
              <label class="field-label" for=${`step-cel-${ctx.index}`}>CEL expression</label>
              <textarea
                id=${`step-cel-${ctx.index}`}
                class="cel-textarea ${hasErr ? 'has-error' : ''}"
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
              ? html`
                  <div class="step-reject-fields">
                    <sl-input
                      size="small"
                      label="Step reject reason (optional)"
                      ?disabled=${ctx.readonly}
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
                      ?disabled=${ctx.readonly}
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
      format: this.format,
      name: this.name || 'inline-draft',
      description: this.description,
      enabled: this.enabled,
      mode: this.mode,
      surfaces: this.selectedSurfaces,
      allSenders: this.allSenders,
      senderAgentIds: this.senderAgentIds,
      recipientKinds: this.recipientKinds,
      recipientAgentIds: this.recipientAgentIds,
      violationRule: this.violationRule,
      steps: this.steps,
      onFailed: this.onFailed,
      onFailedReasons: this.onFailedReasons,
      rejectReason: this.rejectReason,
      rejectRemediation: this.rejectRemediation,
    });
    return {
      ...(payload.name !== undefined ? { name: payload.name } : {}),
      ...(payload.description !== undefined ? { description: payload.description } : {}),
      ...(payload.mode !== undefined ? { mode: payload.mode } : {}),
      ...(payload.scope !== undefined ? { scope: payload.scope } : {}),
      ...(payload.violation_rule !== undefined ? { violation_rule: payload.violation_rule } : {}),
      ...(payload.steps !== undefined ? { steps: payload.steps } : {}),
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

    // O2: Do not allow saving an authored chain when chain authoring is unavailable on this hub.
    if (this.policy && isAuthoredChainPolicy(this.policy) && !this.canAuthorChain) {
      return;
    }

    // R1: Every mode or enable change on an existing policy (including legacy -> chain
    // conversion that changes mode) requires an explicit confirmation dialog before PATCH.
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
          converting: this.convertingFromLegacy,
        };
        return;
      }
    }

    await this.executeSave();
  }

  private async executeSave(): Promise<void> {
    if (this.saving || !this.projectId) return;

    this.pendingSaveConfirm = null;
    this.saving = true;
    this.formError = null;
    this.rowErrors = {};
    this.legacyRuleError = null;
    this.revisionConflict = null;

    const isEdit = Boolean(this.policy);
    const payload = buildPolicyPayload({
      isEdit,
      existingRevision: this.policy?.revision,
      existingMode: this.policy?.mode,
      existingEnabled: this.policy?.enabled,
      existingScope: this.policy?.scope,
      format: this.format,
      name: this.name,
      description: this.description,
      enabled: this.enabled,
      mode: this.mode,
      surfaces: this.selectedSurfaces,
      allSenders: this.allSenders,
      senderAgentIds: this.senderAgentIds,
      recipientKinds: this.recipientKinds,
      recipientAgentIds: this.recipientAgentIds,
      violationRule: this.violationRule,
      steps: this.steps,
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
        const mapped = mapPolicyErrorToUi(parsed, this.steps, this.format);
        if (mapped.isRevisionConflict) {
          this.revisionConflict = {
            message: mapped.bannerMessage,
            expected: mapped.conflictExpected,
            current: mapped.conflictCurrent,
          };
        } else {
          this.rowErrors = mapped.rowErrors;
          this.legacyRuleError = mapped.legacyRuleError;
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
          title = pending.converting
            ? `Convert "${this.name}" to ENFORCE chain?`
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

  override render() {
    const isEdit = Boolean(this.policy);
    const isAuthoredChain = Boolean(this.policy && isAuthoredChainPolicy(this.policy));
    const isLegacyPolicy = Boolean(this.policy && !isAuthoredChain);

    // O2: When CAP is absent or disabled, render a read-only state for authored chains
    // instead of a broken empty form. Row Disable remains usable in the policy list.
    if (isAuthoredChain && !this.canAuthorChain) {
      return html`
        <div class="form-root" data-chain-authoring-unavailable>
          <sl-alert variant="warning" open>
            <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
            <div>
              <strong>Chain authoring isn't available on this hub.</strong>
              <div>
                Ordered chain editing is disabled or not advertised by this hub. Existing chains
                cannot be edited here, though you can still disable or delete this policy from the
                policy list.
              </div>
            </div>
          </sl-alert>
          <div class="section">
            <h3 class="section-title">Stored chain steps (read-only)</h3>
            <scion-step-list-editor
              heading="Chain steps"
              .steps=${getPolicyStepsView(this.policy!)}
              .admittedDialects=${[{ dialect: 'cel', admitted: true, label: 'CEL' }]}
              .readonly=${true}
              .roles=${CHAIN_ROLE_BADGES}
              .renderers=${this.stepRenderers}
            ></scion-step-list-editor>
          </div>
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

    const canConvert =
      isLegacyPolicy &&
      !this.convertingFromLegacy &&
      this.canAuthorChain &&
      !hasSystemOneRule(this.policy!);
    const unsupportedSurfaces = this.storedSurfacesNotAdmitted;

    return html`
      <form class="form-root" @submit=${(e: Event) => void this.handleSave(e)} data-policy-form>
        ${this.storedModeNotAdmitted || unsupportedSurfaces.length > 0
          ? html`
              <sl-alert variant="warning" open data-chain-scope-not-admitted-banner>
                <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                <div>
                  <strong>Stored chain scope is not admitted on this hub.</strong>
                  <div>
                    ${this.storedModeNotAdmitted
                      ? `Stored mode "${this.mode}" is not currently admitted for chain authoring. `
                      : ''}
                    ${unsupportedSurfaces.length > 0
                      ? `Stored surfaces (${unsupportedSurfaces.join(', ')}) are not currently admitted for chain authoring. `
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
        ${this.conversionNote
          ? html`
              <sl-alert variant="warning" open data-conversion-warning>
                <sl-icon slot="icon" name="info-circle"></sl-icon>
                ${this.conversionNote}
              </sl-alert>
            `
          : nothing}

        <div class="section">
          <div class="section-header">
            <h3 class="section-title">General</h3>
            ${!isEdit
              ? html`
                  <sl-radio-group
                    label="Policy format"
                    size="small"
                    .value=${this.format}
                    data-format-select
                    @sl-change=${(e: Event) => {
                      const rg = e.target as HTMLInputElement;
                      this.handleSwitchFormat(rg.value as AuthoringFormat);
                    }}
                  >
                    ${this.canAuthorChain
                      ? html`<sl-radio-button value="chain" data-format-chain
                          >Ordered CEL chain</sl-radio-button
                        >`
                      : nothing}
                    <sl-radio-button value="legacy" data-format-legacy
                      >Legacy CEL rule</sl-radio-button
                    >
                  </sl-radio-group>
                `
              : nothing}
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
              group-set fan-out, mention fan-out, and broadcast are never chain-authorable.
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

          <div>
            <span class="field-label">Recipient kinds (optional — empty matches any)</span>
            <div class="checkbox-group">
              ${RECIPIENT_KIND_OPTIONS.map(
                (k) => html`
                  <sl-checkbox
                    ?checked=${this.recipientKinds.includes(k)}
                    data-recipient-kind=${k}
                    @sl-change=${(e: Event) => {
                      this.toggleRecipientKind(k, (e.target as HTMLInputElement).checked);
                    }}
                  >
                    ${k}
                  </sl-checkbox>
                `
              )}
            </div>
          </div>
        </div>

        <div class="section">
          <div class="section-header">
            <h3 class="section-title">
              ${this.format === 'chain' ? 'Ordered CEL chain steps' : 'Violation rule (legacy CEL)'}
            </h3>
            <div style="display: flex; gap: 0.5rem; align-items: center;">
              ${canConvert
                ? html`
                    <sl-button
                      size="small"
                      variant="warning"
                      outline
                      data-convert-to-chain
                      @click=${() => this.handleConvertLegacyToChain()}
                    >
                      Convert to chain (one-way)
                    </sl-button>
                  `
                : nothing}
              <sl-button
                size="small"
                variant="text"
                data-toggle-fields-ref
                @click=${() => {
                  this.showFieldsRef = !this.showFieldsRef;
                }}
              >
                ${this.showFieldsRef ? 'Hide fields reference' : 'Fields reference'}
              </sl-button>
            </div>
          </div>

          ${this.showFieldsRef
            ? html`
                <div class="fields-ref" data-fields-reference>
                  <strong>CEL activation fields</strong>
                  <ul>
                    ${CEL_FIELDS_REFERENCE.map(
                      (f) => html`<li><code>${f.field}</code> — ${f.desc}</li>`
                    )}
                  </ul>
                </div>
              `
            : nothing}
          ${this.format === 'chain'
            ? html`
                <p class="help-text">
                  Steps run top to bottom. Validation runs on Save only. Guard false skips the
                  policy; violation true rejects the send.
                </p>
                <scion-step-list-editor
                  data-chain-step-editor
                  heading="Chain steps"
                  addLabel="Add CEL step"
                  emptyText="Add at least one violation step."
                  .steps=${this.steps}
                  .admittedDialects=${this.admittedDialects}
                  .rowErrors=${this.rowErrors}
                  .maxSteps=${this.effectiveMaxSteps}
                  .roles=${CHAIN_ROLE_BADGES}
                  .renderers=${this.stepRenderers}
                  .createStep=${() => this.makeDefaultStep()}
                  @steps-changed=${(e: CustomEvent<{ steps: MessagePolicyStep[] }>) => {
                    this.steps = e.detail.steps;
                  }}
                ></scion-step-list-editor>
              `
            : html`
                <div>
                  <label class="field-label" for="legacy-violation-rule">
                    Violation rule (CEL — true = violation)
                  </label>
                  <textarea
                    id="legacy-violation-rule"
                    class="cel-textarea ${this.legacyRuleError ? 'has-error' : ''}"
                    spellcheck="false"
                    placeholder="!message.has_choices && message.body.contains('Option A')"
                    .value=${this.violationRule}
                    data-legacy-violation-rule
                    @input=${(e: Event) => {
                      this.violationRule = (e.target as HTMLTextAreaElement).value;
                    }}
                  ></textarea>
                  ${this.legacyRuleError
                    ? html`
                        <div class="inline-error" role="alert" data-legacy-rule-error>
                          ${this.legacyRuleError.line !== undefined
                            ? html`<span class="error-pos"
                                >${this.legacyRuleError.line}${this.legacyRuleError.column !==
                                undefined
                                  ? `:${this.legacyRuleError.column}`
                                  : ''}</span
                              >`
                            : nothing}
                          <span>
                            ${this.legacyRuleError.category
                              ? `[${this.legacyRuleError.category}] `
                              : ''}${this.legacyRuleError.message}
                          </span>
                        </div>
                      `
                    : nothing}
                </div>

                ${isLegacyPolicy
                  ? html`
                      <div>
                        <sl-button
                          size="small"
                          variant="text"
                          data-toggle-legacy-chain-view
                          @click=${() => {
                            this.showLegacyChainPreview = !this.showLegacyChainPreview;
                          }}
                        >
                          ${this.showLegacyChainPreview
                            ? 'Hide read-only chain view'
                            : 'Show read-only chain view'}
                        </sl-button>
                        ${this.showLegacyChainPreview
                          ? html`
                              <scion-step-list-editor
                                data-legacy-readonly-chain
                                heading="Legacy policy as chain (read-only)"
                                .steps=${getPolicyStepsView(this.policy!)}
                                .admittedDialects=${this.admittedDialects}
                                .readonly=${true}
                                .roles=${CHAIN_ROLE_BADGES}
                                .renderers=${this.stepRenderers}
                              ></scion-step-list-editor>
                            `
                          : nothing}
                      </div>
                    `
                  : nothing}
              `}
        </div>

        <div class="section">
          <h3 class="section-title">Failure &amp; rejection handling</h3>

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
              <span class="field-label" style="margin: 0;">Per-reason failure overrides</span>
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
            ${this.onFailedReasons.map(
              (ov, idx) => html`
                <div class="override-row" data-failed-reason-row=${idx}>
                  <sl-select
                    size="small"
                    label="Failure reason"
                    hoist
                    .value=${ov.reason}
                    @sl-change=${(e: Event) => {
                      const next = [...this.onFailedReasons];
                      next[idx] = { ...ov, reason: (e.target as HTMLSelectElement).value };
                      this.onFailedReasons = next;
                    }}
                  >
                    ${KNOWN_CEL_FAILURE_REASONS.map(
                      (r) => html`<sl-option value=${r}>${r}</sl-option>`
                    )}
                  </sl-select>
                  <sl-select
                    size="small"
                    label="Outcome"
                    hoist
                    .value=${ov.outcome}
                    @sl-change=${(e: Event) => {
                      const next = [...this.onFailedReasons];
                      next[idx] = {
                        ...ov,
                        outcome: (e.target as HTMLSelectElement).value as MessagePolicyOutcome,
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
                      this.onFailedReasons = this.onFailedReasons.filter((_, i) => i !== idx);
                    }}
                  ></sl-icon-button>
                </div>
              `
            )}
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
                ? this.convertingFromLegacy
                  ? 'Convert & Save'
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
