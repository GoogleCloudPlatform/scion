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
 * Shared TypeScript types for the Project Message Policies UI (U1 read-only + U2 CEL authoring/chains).
 * Mirrors `pkg/store/message_policy_store.go`, `pkg/messagepolicy/validate.go`,
 * `pkg/messagepolicy/chain.go`, `pkg/messagepolicy/projection.go`,
 * and `pkg/hub/handlers_message_policies.go`.
 */

export type MessagePolicyMode = 'shadow' | 'enforce';
export type MessagePolicyOutcome = 'admit' | 'reject';
export type MessagePolicyClass = 'pass' | 'violation' | 'uncertain' | 'failed';
export type MessagePolicyDecisionAction = 'admitted' | 'rejected' | 'shadow';
export type MessagePolicyStepRole = 'guard' | 'violation' | 'judgment';
export type MessagePolicyStepDialect = 'cel' | 'system_one';
export type VerdictMappingOp = '>=' | '>' | '<=' | '<';
export type VerdictMappingVerdict = 'reject' | 'skip_policy';
export type PortableMetricDirection = 'higher_stronger' | 'lower_stronger';

export const MAX_CHAIN_STEPS = 8;

export interface MessagePolicyAnswerMatch {
  bool?: boolean | undefined;
  choice?: string | undefined;
}

export interface MessagePolicyMetricFloor {
  metric: string;
  op: VerdictMappingOp;
  value: number;
}

export interface MessagePolicyVerdictMapping {
  question: string;
  answer_match?: MessagePolicyAnswerMatch | undefined;
  metric: string;
  op: VerdictMappingOp;
  threshold: number;
  verdict: VerdictMappingVerdict;
  floor?: MessagePolicyMetricFloor | undefined;
}

export interface MessagePolicyStep {
  id: string;
  role: MessagePolicyStepRole;
  dialect: MessagePolicyStepDialect;
  expr?: string;
  system_one?: unknown;
  reason?: string;
  remediation?: string;
  verdict_mapping?: MessagePolicyVerdictMapping | undefined;
  readonly?: boolean;
  /** Preserves unknown fields on round-trip edits without altering them. */
  [extraKey: string]: unknown;
}

export interface CoverageInfo {
  enforced_surfaces: string[];
  uncovered_agent_paths: string[];
}

export interface MessagePolicySenderSelector {
  agent_ids?: string[];
  all_agents?: boolean;
}

export interface MessagePolicyRecipientSelector {
  kinds?: string[];
  agent_ids?: string[];
}

export interface MessagePolicyScope {
  surfaces: string[];
  sender?: MessagePolicySenderSelector;
  recipient?: MessagePolicyRecipientSelector;
}

export interface ChainStepKind {
  readonly role: MessagePolicyStepRole;
  readonly dialect: MessagePolicyStepDialect;
}

export interface PortableMetricDecl {
  readonly name: string;
  readonly unit: string;
  readonly min: number;
  readonly max: number;
  readonly direction: PortableMetricDirection;
  readonly primitives: readonly string[];
  readonly requires: string;
}

export interface ChainAuthoringJudgmentMapping {
  readonly ops: readonly VerdictMappingOp[];
  readonly verdicts: readonly VerdictMappingVerdict[];
  readonly portable_metrics: readonly PortableMetricDecl[];
}

export interface NativeMetricDecl {
  name: string;
  unit: string;
  min: number;
  max: number;
  higher_means?: string;
  source: string;
}

/**
 * Credential-free instance discovery projection from
 * `GET /api/v1/projects/{id}/system-one/available-instances` (A2).
 */
export interface SystemOneAvailableInstanceMeta {
  name: string;
  adapter: string;
  model?: string;
  enabled: boolean;
  questionTypes?: string[];
  distributionCompleteness?: Record<string, string>;
  nativeMetrics?: NativeMetricDecl[];
  abstains?: boolean;
}

/**
 * Server-advertised structural admission for ordered rule-chain authoring
 * (CAP + P4+P5 contract on GET list and GET single message-policy responses).
 * Describes structural admission only; mutations still gate on `_capabilities.actions`.
 */
export interface ChainAuthoringCapabilities {
  readonly enabled: boolean;
  readonly chain_version: number;
  readonly surfaces: readonly string[];
  readonly modes: readonly MessagePolicyMode[];
  readonly step_kinds: readonly ChainStepKind[];
  readonly max_steps: number;
  readonly max_judgment_steps?: number;
  readonly judgment_mapping?: ChainAuthoringJudgmentMapping;
}

export interface MessagePolicy {
  id: string;
  project_id: string;
  name: string;
  description?: string;
  enabled: boolean;
  mode: string;
  scope: MessagePolicyScope;
  violation_rule?: string;
  system_one_rule?: string;
  system_one_refs?: string[];
  steps?: MessagePolicyStep[];
  needs_reauthoring?: boolean;
  /** Read-only compatibility field from pre-R-A servers (`'legacy_mapped'` | `'authored'`); never sent on requests. */
  readonly chain_source?: string;
  chain_authoring?: ChainAuthoringCapabilities;
  on_uncertain?: string;
  on_failed: string;
  on_failed_reasons?: Record<string, string>;
  reject_reason?: string;
  reject_remediation?: string;
  revision: number;
  created_by?: string;
  updated_by?: string;
  created_at: string;
  updated_at: string;
  coverage?: CoverageInfo;
}

export interface ListMessagePoliciesResponse {
  policies: MessagePolicy[];
  coverage: CoverageInfo;
  chain_authoring?: ChainAuthoringCapabilities;
  next_cursor?: string;
  total_count: number;
}

export interface MessagePolicyPresetSystemOneRequirements {
  primitives?: string[];
  requires_distribution?: boolean;
}

export interface MessagePolicyPresetPolicySpec {
  name: string;
  description?: string;
  mode: MessagePolicyMode;
  enabled: boolean;
  scope: MessagePolicyScope;
  on_uncertain?: MessagePolicyOutcome;
  on_failed: MessagePolicyOutcome;
  on_failed_reasons?: Record<string, MessagePolicyOutcome>;
  reject_reason?: string;
  reject_remediation?: string;
  steps: MessagePolicyStep[];
}

export interface MessagePolicyPreset {
  id: string;
  title: string;
  summary: string;
  requires_system_one: boolean;
  system_one_requirements?: MessagePolicyPresetSystemOneRequirements;
  policy: MessagePolicyPresetPolicySpec;
}

export interface ListMessagePolicyPresetsResponse {
  presets: MessagePolicyPreset[];
}

export interface RuleRefProjection {
  consumer?: string;
  rule_id?: string;
  revision?: number;
  content_hash?: string;
  dialect?: string;
  native?: boolean;
}

export interface MetricProjection {
  name: string;
  value: number;
  unit?: string;
}

export interface AnswerProjection {
  question_id: string;
  primitive: string;
  status: string;
  required: boolean;
  abstained?: boolean;
  tied?: boolean;
  bool?: boolean;
  choice?: string;
  distribution?: Record<string, number>;
  metrics?: Record<string, MetricProjection>;
  native_metrics?: Record<string, MetricProjection>;
  reported_model?: string;
  notes?: string[];
}

export interface AttemptProjection {
  instance?: string;
  instance_revision?: number;
  adapter?: string;
  adapter_version?: string;
  configured_model?: string;
  reported_model?: string;
  location?: string;
  duration_ms: number;
  requests?: number;
  retries?: number;
  outcome?: string;
  reason?: string;
  http_status_class?: string;
}

export interface InputFieldProjection {
  name: string;
  bytes: number;
  truncated?: boolean;
}

export interface EvaluationUsageProjection {
  input_tokens?: number;
  output_tokens?: number;
  total_tokens?: number;
  requests?: number;
  retries?: number;
}

/**
 * Content-free System One evaluation projection persisted on
 * `message_policy_decisions.evaluation`. Carries no message body, prompt text,
 * or copy facts.
 */
export interface EvaluationProjection {
  eval_id?: string;
  rule?: RuleRefProjection;
  class?: string;
  reason?: string;
  configured_model?: string;
  resolved_model?: string;
  model_unreported?: boolean;
  instance?: string;
  answers?: Record<string, AnswerProjection>;
  attempts?: AttemptProjection[];
  fallback_used?: boolean;
  fallback_cause?: string;
  cache_hit?: boolean;
  source_eval_id?: string;
  revalidation_due?: boolean;
  input_fields?: InputFieldProjection[];
  truncated?: boolean;
  elapsed_ms?: number;
  usage?: EvaluationUsageProjection;
}

export interface MessagePolicyDecision {
  id: string;
  project_id: string;
  policy_id: string;
  policy_name?: string;
  policy_revision: number;
  mode: string;
  surface: string;
  sender_kind?: string;
  sender_id?: string;
  recipient_kind?: string;
  recipient_id?: string;
  message_id?: string;
  class: string;
  action: string;
  reason?: string;
  cel_error_reason?: string;
  evaluation?: EvaluationProjection | null;
  elapsed_ms: number;
  created_at: string;
}

export interface ListMessagePolicyDecisionsResponse {
  decisions: MessagePolicyDecision[];
  next_cursor?: string;
  total_count: number;
}

export interface ProjectAgentSummary {
  id: string;
  name: string;
}

export const KNOWN_ENFORCED_SURFACES: readonly string[] = [
  'agent_to_user',
  'agent_to_conversation',
  'agent_dm',
  'mention_delivery',
];

const SURFACE_LABELS: Record<string, string> = {
  agent_to_user: 'agent → user',
  agent_to_conversation: 'agent → conversation',
  agent_dm: 'agent DM',
  mention_delivery: 'mention delivery',
  group_post: 'group post',
  group_set: 'group-set fan-out',
  mention_fanout: 'mention fan-out',
};

export function formatSurfaceLabel(surface: string): string {
  return SURFACE_LABELS[surface] ?? surface;
}

export function hasSystemOneRule(policy: MessagePolicy): boolean {
  return Boolean(
    (policy.system_one_rule && policy.system_one_rule.trim().length > 0) ||
    (policy.system_one_refs && policy.system_one_refs.length > 0) ||
    (policy.steps && policy.steps.some((s) => s.dialect === 'system_one' || s.role === 'judgment'))
  );
}

/**
 * Returns true when a policy is an old-format (legacy) row returned read-only
 * by GET:
 * 1. `needs_reauthoring === true` (R-A server marker, including rows with mapped steps);
 * 2. `chain_source === 'legacy_mapped'` (pre-R-A server shape with mapped steps);
 * 3. No `steps[]` array with a legacy `violation_rule` or `system_one_rule` present.
 */
export function isLegacyFormatPolicy(policy: MessagePolicy): boolean {
  if (policy.needs_reauthoring === true) return true;
  if (policy.chain_source === 'legacy_mapped') return true;
  const hasSteps = Array.isArray(policy.steps) && policy.steps.length > 0;
  if (hasSteps) return false;
  return Boolean(
    (policy.violation_rule && policy.violation_rule.trim().length > 0) ||
    (policy.system_one_rule && policy.system_one_rule.trim().length > 0)
  );
}

/**
 * Returns the read-only steps view for any policy:
 * - Current-format policies return their `steps` directly.
 * - Legacy-format policies (no `steps[]`, read-only `violation_rule`/`system_one_rule`)
 *   synthesize `[judgment?, violation]` for read-only display only (never used to
 *   prefill an editor).
 */
export function getPolicyStepsView(policy: MessagePolicy): MessagePolicyStep[] {
  if (Array.isArray(policy.steps) && policy.steps.length > 0) {
    return policy.steps;
  }
  const out: MessagePolicyStep[] = [];
  if (policy.system_one_rule && policy.system_one_rule.trim().length > 0) {
    out.push({
      id: 'judgment',
      role: 'judgment',
      dialect: 'system_one',
      system_one: policy.system_one_rule,
      readonly: true,
    });
  }
  if (policy.violation_rule && policy.violation_rule.trim().length > 0) {
    out.push({
      id: 'violation',
      role: 'violation',
      dialect: 'cel',
      expr: policy.violation_rule,
    });
  }
  return out;
}

export interface CreateMessagePolicyRequest {
  name: string;
  description?: string;
  enabled?: boolean;
  mode?: MessagePolicyMode;
  scope: MessagePolicyScope;
  steps: MessagePolicyStep[];
  on_uncertain?: MessagePolicyOutcome;
  on_failed: MessagePolicyOutcome;
  on_failed_reasons?: Record<string, MessagePolicyOutcome>;
  reject_reason?: string;
  reject_remediation?: string;
}

export interface PatchMessagePolicyRequest {
  name?: string;
  description?: string;
  enabled?: boolean;
  mode?: MessagePolicyMode;
  scope?: MessagePolicyScope;
  steps?: MessagePolicyStep[];
  on_uncertain?: MessagePolicyOutcome;
  on_failed?: MessagePolicyOutcome;
  on_failed_reasons?: Record<string, MessagePolicyOutcome>;
  reject_reason?: string;
  reject_remediation?: string;
  expected_revision?: number;
}

export interface MessagePolicyInlineSpec {
  name?: string;
  description?: string;
  mode?: MessagePolicyMode;
  scope?: MessagePolicyScope;
  steps: MessagePolicyStep[];
  on_uncertain?: MessagePolicyOutcome;
  on_failed?: MessagePolicyOutcome;
  on_failed_reasons?: Record<string, MessagePolicyOutcome>;
  reject_reason?: string;
  reject_remediation?: string;
}

export interface SyntheticStepAnswer {
  status?: 'answered' | 'refused' | 'abstained';
  bool?: boolean;
  choice?: string;
  metrics?: Record<string, number>;
  native_metrics?: Record<string, number>;
}

export interface SyntheticStepJudgment {
  flags?: Record<string, boolean>;
  labels?: Record<string, string>;
  answers?: Record<string, SyntheticStepAnswer>;
}

export interface MessagePolicyTestSample {
  surface?: string;
  body: string;
  type?: string;
  has_choices?: boolean;
  urgent?: boolean;
  attachment_count?: number;
  sender?: {
    kind?: string;
    id?: string;
    slug?: string;
  };
  recipient?: {
    kind?: string;
    id?: string;
    slug?: string;
  };
  step_judgments?: Record<string, SyntheticStepJudgment>;
}

export interface TestMessagePolicyRequest {
  policy?: MessagePolicyInlineSpec;
  sample: MessagePolicyTestSample;
}

export interface TestMessagePolicyDecidingStep {
  id: string;
  role: string;
}

export interface TestMessagePolicyStepResult {
  index: number;
  id: string;
  role: string;
  dialect: string;
  executed: boolean;
  synthetic?: boolean;
  class?: string;
  consumer_handling?: string;
  reason?: string;
  observed?: number;
  duration_ms?: number;
}

/**
 * Content-free response from `POST .../message-policies[/id]/test`.
 * Never echoes the sample message body.
 */
export interface TestMessagePolicyResponse {
  policy_id?: string;
  policy_name: string;
  policy_revision?: number;
  mode: string;
  surface: string;
  scope_matched: boolean;
  class: string;
  reason_code?: string;
  outcome: string;
  action: string;
  reason?: string;
  remediation?: string;
  elapsed_ms: number;
  body_bytes: number;
  body_truncated: boolean;
  through?: number;
  deciding_step?: TestMessagePolicyDecidingStep;
  verdict?: string;
  steps?: TestMessagePolicyStepResult[];
}

export interface StructuredPolicyErrorDetails {
  field?: string;
  path?: string;
  line?: number;
  column?: number;
  category?: string;
  reason?: string;
  step?: string;
  role?: string;
  policy?: string;
  remediation?: string;
  expected_revision?: number;
  current_revision?: number;
  enforced_surfaces?: string[];
  uncovered_agent_paths?: string[];
  experiment?: string;
}

export interface StructuredPolicyError {
  status: number;
  code: string;
  message: string;
  details?: StructuredPolicyErrorDetails | undefined;
  retryAfterSeconds?: number | undefined;
}

/**
 * Parses a non-OK Hub API response into a structured error carrying status,
 * error code, message, typed `details` (line/column, step/role, revision),
 * and `retryAfterSeconds` (from `Retry-After` on 429 responses).
 */
export async function parsePolicyApiError(
  res: Response,
  fallbackMessage: string
): Promise<StructuredPolicyError> {
  let code = '';
  let message = fallbackMessage;
  let details: StructuredPolicyErrorDetails | undefined;

  const rawRetryAfter = res.headers?.get('Retry-After');
  const parsedRetry = rawRetryAfter ? Number.parseInt(rawRetryAfter, 10) : Number.NaN;
  const retryAfterSeconds =
    Number.isFinite(parsedRetry) && parsedRetry > 0 ? parsedRetry : undefined;

  try {
    const data = (await res.json()) as {
      error?:
        | string
        | {
            code?: string;
            message?: string;
            details?: StructuredPolicyErrorDetails;
          };
      message?: string;
      code?: string;
      details?: StructuredPolicyErrorDetails;
    };

    if (data && typeof data.error === 'object' && data.error !== null) {
      if (typeof data.error.code === 'string') code = data.error.code;
      if (typeof data.error.message === 'string' && data.error.message) {
        message = data.error.message;
      }
      if (data.error.details && typeof data.error.details === 'object') {
        details = data.error.details;
      }
    } else {
      if (typeof data?.code === 'string') code = data.code;
      if (typeof data?.error === 'string' && data.error) {
        message = data.error;
      } else if (typeof data?.message === 'string' && data.message) {
        message = data.message;
      }
      if (data?.details && typeof data.details === 'object') {
        details = data.details;
      }
    }
  } catch {
    // Non-JSON error body: fall back to status/fallbackMessage.
  }

  return { status: res.status, code, message, details, retryAfterSeconds };
}

/**
 * Known CEL-only failure reasons offered for NEW `on_failed_reasons` selections
 * (mirrors `KnownFailureReasons()` in `pkg/messagepolicy/validate.go`, excluding
 * legacy `chain_disabled` which R-F tolerates only when already stored unchanged).
 */
export const KNOWN_CEL_FAILURE_REASONS: readonly string[] = [
  'body_truncated',
  'budget_exhausted',
  'canceled',
  'chain_unsupported',
  'compile_error',
  'consumer_not_registered',
  'cost_limit',
  'dialect_not_allowed',
  'empty_consumer',
  'facts_unavailable',
  'invalid_compiled_program',
  'io_not_allowed',
  'missing_input',
  'policy_cap_exceeded',
  'runtime',
  'system_one_cap_exceeded',
  'timeout',
  'type',
  'uninitialized_program',
  'unknown_dialect',
  'unsupported_dialect',
];

/**
 * Closed failure-reason set accepted in `on_failed_reasons` when any System One
 * judgment step is present (mirrors `KnownSystemOneFailureReasons()` in
 * `pkg/messagepolicy/validate.go`: CEL reasons + `dialect_disabled` +
 * `provider.AllFailReasons()`). U3 uncertain reasons are intentionally excluded.
 */
export const KNOWN_SYSTEM_ONE_FAILURE_REASONS: readonly string[] = Object.freeze(
  Array.from(
    new Set([
      ...KNOWN_CEL_FAILURE_REASONS,
      'auth',
      'capacity',
      'circuit_open',
      'content_blocked',
      'dialect_disabled',
      'egress_refused',
      'input_too_large',
      'internal',
      'invalid_request',
      'malformed_response',
      'model_mismatch',
      'no_eligible_instance',
      'provider_refused',
      'rate_limited',
      'threshold_unvalidated',
      'unavailable',
      'unsupported',
    ])
  ).sort()
);
