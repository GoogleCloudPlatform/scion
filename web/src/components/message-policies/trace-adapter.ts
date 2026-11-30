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
 * Adapter from Message Policy `/test` responses to the shared Base B
 * `<scion-step-trace>` component.
 *
 * Enforces Base B security invariants (uish-b-sec, I1-I3):
 * - I1: All label maps (`outcomeLabels`, `reasonLabels`, `roleLabels`,
 *   `dialectLabels`) are frozen objects built strictly from closed engine
 *   enums/constants, never from response payload data.
 * - I2: Step IDs are forwarded only as text data (`StepTraceStep.id`) and are
 *   never bound to `href`, `src`, or any URL sink.
 * - I3: `steps` and `unexecuted` are strictly capped at `MAX_TRACE_STEPS`
 *   before being passed into `<scion-step-trace>`.
 */

import type { StepTraceOutcomeLabels, StepTraceStep } from '../shared/step-trace.js';
import type { TestMessagePolicyResponse } from './types.js';

/**
 * Upper bound on `steps` and `unexecuted` entries forwarded to Base B (I3).
 * Exceeds `MaxMessagePolicyChainSteps` (8) while bounding render work against
 * malformed or oversized payloads.
 */
export const MAX_TRACE_STEPS = 32;

/**
 * Closed set of engine failure/uncertainty reason tokens from:
 * - `pkg/celengine/types.go` (`Reason*`)
 * - `pkg/ruleengine/engine.go` & `pkg/ruleengine/chain_trace.go` (`Reason*`)
 * - `pkg/messagepolicy/validate.go` & `pkg/messagepolicy/classify.go` (`Reason*`)
 */
const ENGINE_REASON_ENTRIES: ReadonlyArray<readonly [string, string]> = [
  ['abstained', 'Abstained'],
  ['admitted_input_key_unavailable', 'Admitted input key unavailable'],
  ['auth', 'Provider authentication failed'],
  ['below_floor', 'Below floor'],
  ['body_truncated', 'Body truncated'],
  ['budget_exhausted', 'Budget exhausted'],
  ['canceled', 'Canceled'],
  ['capacity', 'Provider capacity exceeded'],
  ['chain_disabled', 'Chains disabled'],
  ['chain_unsupported', 'Chain unsupported'],
  ['circuit_open', 'Provider circuit open'],
  ['compile_budget_exhausted', 'Compile budget exhausted'],
  ['compile_error', 'Compile error'],
  ['consumer_not_registered', 'Consumer not registered'],
  ['content_blocked', 'Content blocked by provider'],
  ['cost_limit', 'Cost limit'],
  ['dialect_disabled', 'Dialect disabled'],
  ['dialect_not_allowed', 'Dialect not allowed'],
  ['egress_refused', 'Egress refused'],
  ['empty_consumer', 'Empty consumer'],
  ['eval_failed', 'Evaluation failed'],
  ['facts_unavailable', 'Facts unavailable'],
  ['incompatible_group', 'Incompatible group'],
  ['input_too_large', 'Input too large'],
  ['internal', 'Internal provider error'],
  ['invalid_compiled_program', 'Invalid compiled program'],
  ['invalid_completion', 'Invalid completion'],
  ['invalid_enrichment', 'Invalid enrichment'],
  ['invalid_request', 'Invalid provider request'],
  ['io_not_allowed', 'I/O not allowed'],
  ['malformed_response', 'Malformed provider response'],
  ['mapping_not_applicable', 'Mapping not applicable'],
  ['metric_unavailable', 'Metric unavailable'],
  ['missing_input', 'Missing input'],
  ['model_mismatch', 'Model mismatch'],
  ['no_eligible_instance', 'No eligible instance'],
  ['policy_cap_exceeded', 'Policy cap exceeded'],
  ['provider_refused', 'Provider refused'],
  ['rate_limited', 'Provider rate limited'],
  ['runtime', 'Runtime error'],
  ['system_one_cap_exceeded', 'System One cap exceeded'],
  ['threshold_unvalidated', 'Threshold unvalidated'],
  ['tie', 'Probability tie'],
  ['timeout', 'Timeout'],
  ['type', 'Type error'],
  ['unavailable', 'Provider unavailable'],
  ['uncertain', 'Uncertain'],
  ['uninitialized_program', 'Uninitialized program'],
  ['unknown_dialect', 'Unknown dialect'],
  ['unsupported', 'Unsupported by provider'],
  ['unsupported_dialect', 'Unsupported dialect'],
];

/** Closed map for `<scion-step-trace>.reasonLabels` (I1). */
export const POLICY_TRACE_REASON_LABELS: Readonly<StepTraceOutcomeLabels> = Object.freeze(
  Object.fromEntries(
    ENGINE_REASON_ENTRIES.map(([token, label]) => [token, { label, variant: 'warning' as const }])
  )
);

/** Closed map for `<scion-step-trace>.roleLabels` (I1). */
export const POLICY_TRACE_ROLE_LABELS: Readonly<StepTraceOutcomeLabels> =
  Object.freeze<StepTraceOutcomeLabels>({
    guard: { label: 'Guard', variant: 'primary' },
    violation: { label: 'Violation', variant: 'danger' },
    judgment: { label: 'Judgment', variant: 'warning' },
  });

/** Closed map for `<scion-step-trace>.dialectLabels` (I1). */
export const POLICY_TRACE_DIALECT_LABELS: Readonly<StepTraceOutcomeLabels> =
  Object.freeze<StepTraceOutcomeLabels>({
    cel: { label: 'CEL', variant: 'neutral' },
    system_one: { label: 'System One', variant: 'primary' },
    system_one_synthetic: { label: 'System One (synthetic)', variant: 'neutral' },
  });

/**
 * Closed map for `<scion-step-trace>.outcomeLabels` (I1):
 * covers `ruleengine.StepClass`, `messagepolicy.ChainVerdict*`, and
 * `messagepolicy.Handling*` tokens strictly from engine constants.
 */
export const POLICY_TRACE_OUTCOME_LABELS: Readonly<StepTraceOutcomeLabels> =
  Object.freeze<StepTraceOutcomeLabels>({
    // ruleengine.StepClass
    pass: { label: 'Matched', variant: 'success' },
    fail: { label: 'Not matched', variant: 'neutral' },
    uncertain: { label: 'Uncertain', variant: 'warning' },
    failed: { label: 'Failed', variant: 'danger' },
    budget: { label: 'Budget exhausted', variant: 'danger' },
    canceled: { label: 'Canceled', variant: 'warning' },
    skipped: { label: 'Skipped', variant: 'neutral' },

    // messagepolicy.ChainVerdict*
    allow: { label: 'Allow', variant: 'success' },
    skip_policy: { label: 'Skip policy', variant: 'neutral' },
    reject: { label: 'Reject', variant: 'danger' },
    error: { label: 'Error', variant: 'danger' },

    // messagepolicy.Handling*
    continue: { label: 'Continue', variant: 'neutral' },
    'reject:violation': { label: 'Reject (violation)', variant: 'danger' },
    'reject:mapping': { label: 'Reject (mapping)', variant: 'danger' },

    // Closed combinations of HandlingOutcomeFailed / HandlingOutcomeUncert + engine reasons
    ...Object.fromEntries(
      ENGINE_REASON_ENTRIES.flatMap(([token, label]) => [
        [
          `outcome:on_failed:${token}`,
          { label: `On failed (${label})`, variant: 'warning' as const },
        ],
        [
          `outcome:on_uncertain:${token}`,
          { label: `On uncertain (${label})`, variant: 'warning' as const },
        ],
      ])
    ),
  });

export interface AdaptedPolicyStepTrace {
  steps: StepTraceStep[];
  through?: number | undefined;
  decidingIndex?: number | undefined;
  unexecuted: number[];
  verdict?: string | undefined;
  truncated: boolean;
  totalStepCount: number;
}

/**
 * Adapts a `TestMessagePolicyResponse` into props for `<scion-step-trace>`.
 *
 * - Enforces I3 by capping both `steps` and `unexecuted` to `MAX_TRACE_STEPS`.
 * - Resolves `decidingIndex` by matching `deciding_step.id` against the capped
 *   executed steps.
 * - Never includes message body or free-text fields.
 */
export function adaptTestResponseToStepTrace(
  resp: TestMessagePolicyResponse
): AdaptedPolicyStepTrace {
  const rawSteps = Array.isArray(resp.steps) ? resp.steps : [];
  const totalStepCount = rawSteps.length;
  const truncated = totalStepCount > MAX_TRACE_STEPS;
  const bounded = rawSteps.slice(0, MAX_TRACE_STEPS);

  const steps: StepTraceStep[] = [];
  const unexecuted: number[] = [];
  let decidingIndex: number | undefined;

  for (const item of bounded) {
    if (!Number.isInteger(item.index) || item.index < 0) continue;

    if (!item.executed) {
      unexecuted.push(item.index);
      steps.push({
        index: item.index,
        id: item.id,
        role: item.role,
        dialect: item.dialect,
        class: 'skipped',
      });
      continue;
    }

    if (
      decidingIndex === undefined &&
      resp.deciding_step?.id &&
      item.id === resp.deciding_step.id
    ) {
      decidingIndex = item.index;
    }

    steps.push({
      index: item.index,
      id: item.id,
      role: item.role,
      dialect: item.dialect,
      class: item.class ?? '',
      handling: item.consumer_handling,
      reason: item.reason,
      durationMs: typeof item.duration_ms === 'number' ? item.duration_ms : undefined,
    });
  }

  return {
    steps,
    through: typeof resp.through === 'number' ? resp.through : undefined,
    decidingIndex,
    unexecuted,
    verdict: resp.verdict,
    truncated,
    totalStepCount,
  };
}
