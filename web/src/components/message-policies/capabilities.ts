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
 * - If `chain_authoring` is ABSENT (older hub) or `enabled === false`, offer NO
 *   chain-authoring choices while keeping legacy CEL authoring available.
 * - `group_post`, `group_set`, `mention_fanout`, and `broadcast` are NEVER
 *   chain-authorable and are stripped by `sanitizeChainAuthoringCapabilities`.
 */

import type {
  ChainAuthoringCapabilities,
  ChainStepKind,
  MessagePolicyMode,
  MessagePolicyStepDialect,
  MessagePolicyStepRole,
} from './types.js';

export type { ChainAuthoringCapabilities, ChainStepKind };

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

/**
 * Capability state when `chain_authoring` is absent (older hub) or when the
 * chains experiment is disabled (`enabled: false`): no chain-authoring choices
 * are offered, while legacy CEL authoring remains available.
 */
export const DISABLED_CHAIN_CAPABILITIES: ChainAuthoringCapabilities = Object.freeze({
  enabled: false,
  chain_version: 1,
  surfaces: Object.freeze([]),
  modes: Object.freeze([]),
  step_kinds: Object.freeze([]),
  max_steps: 0,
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
});

/**
 * Fixture representing a Post-W (W-present) deployment:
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
});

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
  };
}

/**
 * Extracts and sanitizes `chain_authoring` from a GET list or GET single
 * message-policy response. When the field is absent (older hub) or
 * `enabled: false`, returns `DISABLED_CHAIN_CAPABILITIES` so no chain-authoring
 * choices are offered while legacy authoring stays available.
 *
 * TODO(cap-signal): Once CAP lands on main, verify GET list and GET single
 * responses always hydrate this via `extractChainAuthoringCapabilities(resp.chain_authoring)`
 * against the live hub (no new endpoint needed).
 */
export function extractChainAuthoringCapabilities(
  response: { chain_authoring?: Partial<ChainAuthoringCapabilities> | null } | null | undefined
): ChainAuthoringCapabilities {
  return sanitizeChainAuthoringCapabilities(response?.chain_authoring);
}
