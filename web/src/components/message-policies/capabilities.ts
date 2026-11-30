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
 * Admission-aware capability seam for message-policy chain authoring (U2 / CAP).
 *
 * CAP contract (top-level `chain_authoring` on GET list and GET single responses):
 * `{ enabled, chain_version: 1, surfaces[], modes[], step_kinds[{ role, dialect }], max_steps }`
 *
 * Binding rules:
 * - Offer ONLY the surfaces, modes, and role+dialect pairs the deployed server admits.
 * - NEVER infer admitted chain scope from the `hub.message_policy_chains` flag,
 *   and never hard-code a rollout phase inside UI components.
 * - `chain_authoring` describes structural admission only: mutations still gate
 *   on `_capabilities.actions`, and server validation remains authoritative.
 * - If `chain_authoring` is ABSENT (older hub) or `enabled === false`, policy
 *   authoring is unavailable on this hub (no legacy fallback; read views stay).
 * - `group_post`, `group_set`, `mention_fanout`, and `broadcast` are NEVER
 *   chain-authorable and are stripped by `sanitizeChainAuthoringCapabilities`.
 */

import type {
  ChainAuthoringCapabilities,
  ChainAuthoringJudgmentMapping,
  ChainStepKind,
  MessagePolicyMode,
  MessagePolicyStepDialect,
  MessagePolicyStepRole,
  PortableMetricDecl,
  PortableMetricDirection,
  VerdictMappingOp,
  VerdictMappingVerdict,
} from './types.js';

export type { ChainAuthoringCapabilities, ChainAuthoringJudgmentMapping, ChainStepKind };

/**
 * Surfaces that are never covered for chain authoring (invariant).
 */
export const NEVER_CHAIN_AUTHORABLE_SURFACES: ReadonlySet<string> = new Set([
  'group_post',
  'group_set',
  'mention_fanout',
  'broadcast',
]);

const KNOWN_MODES: ReadonlySet<string> = new Set<MessagePolicyMode>(['enforce', 'shadow']);
const KNOWN_ROLES: ReadonlySet<string> = new Set<MessagePolicyStepRole>([
  'guard',
  'violation',
  'judgment',
]);
const KNOWN_DIALECTS: ReadonlySet<string> = new Set<MessagePolicyStepDialect>([
  'cel',
  'system_one',
]);
const KNOWN_MAPPING_OPS: ReadonlySet<string> = new Set<VerdictMappingOp>(['>=', '>', '<=', '<']);
const KNOWN_MAPPING_VERDICTS: ReadonlySet<string> = new Set<VerdictMappingVerdict>([
  'reject',
  'skip_policy',
]);
const KNOWN_METRIC_DIRECTIONS: ReadonlySet<string> = new Set<PortableMetricDirection>([
  'higher_stronger',
  'lower_stronger',
]);

export const EMPTY_JUDGMENT_MAPPING: ChainAuthoringJudgmentMapping = Object.freeze({
  ops: Object.freeze([]),
  verdicts: Object.freeze([]),
  portable_metrics: Object.freeze([]),
});

/**
 * Capability state when `chain_authoring` is absent (older hub) or when
 * authoring is disabled (`enabled: false`): policy authoring is unavailable
 * on this hub (no legacy fallback; read views stay).
 */
export const DISABLED_CHAIN_CAPABILITIES: ChainAuthoringCapabilities = Object.freeze({
  enabled: false,
  chain_version: 1,
  surfaces: Object.freeze([]),
  modes: Object.freeze([]),
  step_kinds: Object.freeze([]),
  max_steps: 0,
  max_judgment_steps: 0,
  judgment_mapping: EMPTY_JUDGMENT_MAPPING,
});

/**
 * Fixture representing a Pre-W (P3-before-W) deployment:
 * enforce mode + E1/E2 origin surfaces (`agent_to_user`, `agent_to_conversation`)
 * + CEL `{guard, cel}` / `{violation, cel}` step kinds, max_steps = 8.
 */
export const P3_BEFORE_W_CHAIN_CAPABILITIES: ChainAuthoringCapabilities = Object.freeze({
  enabled: true,
  chain_version: 1,
  surfaces: Object.freeze(['agent_to_user', 'agent_to_conversation']),
  modes: Object.freeze(['enforce'] as const),
  step_kinds: Object.freeze([
    Object.freeze({ role: 'guard' as const, dialect: 'cel' as const }),
    Object.freeze({ role: 'violation' as const, dialect: 'cel' as const }),
  ]),
  max_steps: 8,
  max_judgment_steps: 0,
  judgment_mapping: EMPTY_JUDGMENT_MAPPING,
});

/**
 * Fixture representing a Post-W (W-present, pre-P4+P5) deployment:
 * all four covered surfaces x `{enforce, shadow}` + CEL `{guard, cel}` /
 * `{violation, cel}` step kinds, max_steps = 8.
 */
export const W_PRESENT_CHAIN_CAPABILITIES: ChainAuthoringCapabilities = Object.freeze({
  enabled: true,
  chain_version: 1,
  surfaces: Object.freeze([
    'agent_to_user',
    'agent_to_conversation',
    'agent_dm',
    'mention_delivery',
  ]),
  modes: Object.freeze(['enforce', 'shadow'] as const),
  step_kinds: Object.freeze([
    Object.freeze({ role: 'guard' as const, dialect: 'cel' as const }),
    Object.freeze({ role: 'violation' as const, dialect: 'cel' as const }),
  ]),
  max_steps: 8,
  max_judgment_steps: 0,
  judgment_mapping: EMPTY_JUDGMENT_MAPPING,
});

/**
 * Fixture representing a P4+P5 deployment with System One judgment steps admitted:
 * all four covered surfaces x `{enforce, shadow}` + CEL guard/violation +
 * `{judgment, system_one}`, max_steps = 8, max_judgment_steps = 2, and the
 * authoritative portable metrics from `pkg/systemone/metrics/metrics.go`.
 */
export const P45_JUDGMENT_CHAIN_CAPABILITIES: ChainAuthoringCapabilities = Object.freeze({
  enabled: true,
  chain_version: 1,
  surfaces: Object.freeze([
    'agent_to_user',
    'agent_to_conversation',
    'agent_dm',
    'mention_delivery',
  ]),
  modes: Object.freeze(['enforce', 'shadow'] as const),
  step_kinds: Object.freeze([
    Object.freeze({ role: 'guard' as const, dialect: 'cel' as const }),
    Object.freeze({ role: 'violation' as const, dialect: 'cel' as const }),
    Object.freeze({ role: 'judgment' as const, dialect: 'system_one' as const }),
  ]),
  max_steps: 8,
  max_judgment_steps: 2,
  judgment_mapping: Object.freeze({
    ops: Object.freeze(['>=', '>', '<=', '<'] as const),
    verdicts: Object.freeze(['reject', 'skip_policy'] as const),
    portable_metrics: Object.freeze([
      Object.freeze({
        name: 'p_top',
        unit: 'probability',
        min: 0,
        max: 1,
        direction: 'higher_stronger' as const,
        primitives: Object.freeze(['bool', 'choice']),
        requires: 'returns_distribution',
      }),
      Object.freeze({
        name: 'margin',
        unit: 'probability',
        min: 0,
        max: 1,
        direction: 'higher_stronger' as const,
        primitives: Object.freeze(['bool', 'choice']),
        requires: 'returns_distribution',
      }),
      Object.freeze({
        name: 'norm_entropy',
        unit: 'fraction',
        min: 0,
        max: 1,
        direction: 'lower_stronger' as const,
        primitives: Object.freeze(['bool', 'choice']),
        requires: 'returns_distribution',
      }),
    ]),
  }),
});

function sanitizeJudgmentMapping(
  raw: Partial<ChainAuthoringJudgmentMapping> | null | undefined
): ChainAuthoringJudgmentMapping {
  if (!raw || typeof raw !== 'object') {
    return EMPTY_JUDGMENT_MAPPING;
  }

  const ops: VerdictMappingOp[] = [];
  for (const op of raw.ops ?? []) {
    if (KNOWN_MAPPING_OPS.has(op) && !ops.includes(op)) {
      ops.push(op);
    }
  }

  const verdicts: VerdictMappingVerdict[] = [];
  for (const v of raw.verdicts ?? []) {
    if (KNOWN_MAPPING_VERDICTS.has(v) && !verdicts.includes(v)) {
      verdicts.push(v);
    }
  }

  const portableMetrics: PortableMetricDecl[] = [];
  const seenNames = new Set<string>();
  for (const m of raw.portable_metrics ?? []) {
    if (!m || typeof m !== 'object') continue;
    if (typeof m.name !== 'string' || !m.name || seenNames.has(m.name)) continue;
    if (typeof m.min !== 'number' || !Number.isFinite(m.min)) continue;
    if (typeof m.max !== 'number' || !Number.isFinite(m.max)) continue;
    if (!KNOWN_METRIC_DIRECTIONS.has(m.direction)) continue;
    seenNames.add(m.name);
    portableMetrics.push({
      name: m.name,
      unit: typeof m.unit === 'string' ? m.unit : '',
      min: m.min,
      max: m.max,
      direction: m.direction,
      primitives: Array.isArray(m.primitives)
        ? m.primitives.filter((p): p is string => typeof p === 'string')
        : [],
      requires: typeof m.requires === 'string' ? m.requires : '',
    });
  }

  return { ops, verdicts, portable_metrics: portableMetrics };
}

/**
 * Reports whether the current Hub AND client feature flag admit authoring new
 * System One judgment steps (`{role: 'judgment', dialect: 'system_one'}` in
 * `chain_authoring.step_kinds`, `max_judgment_steps > 0`, and `hub.system_one` on).
 */
export function hasJudgmentStepAdmission(
  caps: ChainAuthoringCapabilities,
  systemOneOn: boolean
): boolean {
  if (!systemOneOn || !caps.enabled) return false;
  const admitsPair = caps.step_kinds.some(
    (k) => k.role === 'judgment' && k.dialect === 'system_one'
  );
  if (!admitsPair) return false;
  const maxJ = caps.max_judgment_steps ?? 0;
  return Number.isInteger(maxJ) && maxJ > 0;
}

/**
 * Sanitizes a raw `chain_authoring` payload:
 * - Absent / null / `enabled !== true` returns `DISABLED_CHAIN_CAPABILITIES`.
 * - Strips never-authorable surfaces (`group_post`, `group_set`, `mention_fanout`, `broadcast`).
 * - Deduplicates and filters `modes` and `step_kinds` `{role, dialect}` pairs to closed tokens.
 * - Normalizes `max_steps` to a non-negative integer.
 */
export function sanitizeChainAuthoringCapabilities(
  raw: Partial<ChainAuthoringCapabilities> | null | undefined
): ChainAuthoringCapabilities {
  if (!raw || raw.enabled !== true) {
    return DISABLED_CHAIN_CAPABILITIES;
  }

  const maxSteps =
    typeof raw.max_steps === 'number' && Number.isInteger(raw.max_steps) && raw.max_steps > 0
      ? raw.max_steps
      : 0;
  if (maxSteps === 0) {
    return DISABLED_CHAIN_CAPABILITIES;
  }

  const surfaces: string[] = [];
  for (const s of raw.surfaces ?? []) {
    if (typeof s === 'string' && s && !NEVER_CHAIN_AUTHORABLE_SURFACES.has(s)) {
      if (!surfaces.includes(s)) surfaces.push(s);
    }
  }

  const modes: MessagePolicyMode[] = [];
  for (const m of raw.modes ?? []) {
    if (KNOWN_MODES.has(m) && !modes.includes(m)) {
      modes.push(m);
    }
  }

  const stepKinds: ChainStepKind[] = [];
  const seenPairs = new Set<string>();
  for (const pair of raw.step_kinds ?? []) {
    if (!pair || typeof pair !== 'object') continue;
    const { role, dialect } = pair;
    if (!KNOWN_ROLES.has(role) || !KNOWN_DIALECTS.has(dialect)) continue;
    const key = `${role}:${dialect}`;
    if (!seenPairs.has(key)) {
      seenPairs.add(key);
      stepKinds.push({ role, dialect });
    }
  }

  const admitsJudgment = stepKinds.some((k) => k.role === 'judgment' && k.dialect === 'system_one');
  const maxJudgmentSteps =
    admitsJudgment &&
    typeof raw.max_judgment_steps === 'number' &&
    Number.isInteger(raw.max_judgment_steps) &&
    raw.max_judgment_steps > 0
      ? raw.max_judgment_steps
      : 0;
  const judgmentMapping = admitsJudgment
    ? sanitizeJudgmentMapping(raw.judgment_mapping)
    : EMPTY_JUDGMENT_MAPPING;

  return {
    enabled: true,
    chain_version:
      typeof raw.chain_version === 'number' && Number.isInteger(raw.chain_version)
        ? raw.chain_version
        : 1,
    surfaces,
    modes,
    step_kinds: stepKinds,
    max_steps: maxSteps,
    max_judgment_steps: maxJudgmentSteps,
    judgment_mapping: judgmentMapping,
  };
}

/**
 * Extracts and sanitizes `chain_authoring` from a GET list (`ListMessagePoliciesResponse`)
 * or GET single (`MessagePolicyResponse`) message-policy response (CAP contract,
 * merged in GoogleCloudPlatform/scion#5980 / `pkg/messagepolicy/validate.go`
 * `ChainAuthoringScopeInfo`).
 *
 * When the field is absent (older hub) or `enabled: false`, returns
 * `DISABLED_CHAIN_CAPABILITIES` so policy authoring shows the unavailable state
 * (no legacy fallback; read views stay).
 */
export function extractChainAuthoringCapabilities(
  response: { chain_authoring?: Partial<ChainAuthoringCapabilities> | null } | null | undefined
): ChainAuthoringCapabilities {
  return sanitizeChainAuthoringCapabilities(response?.chain_authoring);
}
