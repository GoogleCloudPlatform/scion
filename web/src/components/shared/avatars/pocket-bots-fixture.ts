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
 * Local catalog fixture and deterministic helpers for the Pocket Bots avatar
 * family (20 bodies × 5 finishes = 100 combinations). Used by unit tests,
 * visual exit checks, and future Phase 3 integration.
 */

import { POCKET_BOT_BODIES, POCKET_BOT_BODY_IDS } from './pocket-bots.js';
import { POCKET_BOT_FINISH_IDS, POCKET_BOT_FINISHES } from './pocket-bots-palettes.js';
import type {
  AgentAvatarAssignment,
  AvatarFamilyId,
  AvatarRailState,
  PocketBotBodyId,
  PocketBotFinishId,
} from './types.js';

export const POCKET_BOTS_FAMILY_ID: AvatarFamilyId = 'pocket-bots';

export interface PocketBotCatalogEntry extends AgentAvatarAssignment {
  readonly id: `${PocketBotBodyId}:${PocketBotFinishId}`;
  readonly label: string;
}

/**
 * All 100 Pocket Bot combinations (20 bodies × 5 finishes), ordered by body
 * first so consecutive assignments spread silhouettes before repeating.
 */
export const POCKET_BOT_CATALOG: readonly PocketBotCatalogEntry[] = POCKET_BOT_FINISH_IDS.flatMap(
  (finish) =>
    POCKET_BOT_BODY_IDS.map((body) => ({
      id: `${body}:${finish}` as const,
      family: POCKET_BOTS_FAMILY_ID,
      body,
      finish,
      label: `${POCKET_BOT_BODIES[body].name} (${POCKET_BOT_FINISHES[finish].label})`,
    }))
);

export interface SampleAgentAvatarFixture {
  readonly agentId: string;
  readonly agentName: string;
  readonly state: AvatarRailState;
  readonly assignment: AgentAvatarAssignment;
}

/**
 * Sample agent assignments covering all six rail states for local fixtures,
 * tests, and visual inspection sheets.
 */
export const SAMPLE_AGENT_ASSIGNMENTS: readonly SampleAgentAvatarFixture[] = [
  {
    agentId: 'agent-coordinator',
    agentName: 'Coordinator',
    state: 'active',
    assignment: { family: POCKET_BOTS_FAMILY_ID, body: 'pip', finish: 'jade' },
  },
  {
    agentId: 'agent-architect',
    agentName: 'Architect',
    state: 'idle',
    assignment: { family: POCKET_BOTS_FAMILY_ID, body: 'mox', finish: 'copper' },
  },
  {
    agentId: 'agent-researcher',
    agentName: 'Researcher',
    state: 'waiting',
    assignment: { family: POCKET_BOTS_FAMILY_ID, body: 'dot', finish: 'sky' },
  },
  {
    agentId: 'agent-reviewer',
    agentName: 'Reviewer',
    state: 'error',
    assignment: { family: POCKET_BOTS_FAMILY_ID, body: 'bit', finish: 'iris' },
  },
  {
    agentId: 'agent-builder',
    agentName: 'Builder',
    state: 'suspended',
    assignment: { family: POCKET_BOTS_FAMILY_ID, body: 'rotor', finish: 'honey' },
  },
  {
    agentId: 'agent-scribe',
    agentName: 'Scribe',
    state: 'static',
    assignment: { family: POCKET_BOTS_FAMILY_ID, body: 'fin', finish: 'jade' },
  },
];

/**
 * Compute a deterministic negative CSS animation-delay in seconds within
 * `(-periodSeconds, 0]` using 32-bit FNV-1a so multiple agents in the same
 * rail blink and bounce independently without popping on initial render.
 */
export function computePhaseOffset(seed: string, periodSeconds = 5.2): number {
  if (!seed || periodSeconds <= 0) {
    return 0;
  }
  let hash = 0x811c9dc5;
  for (let i = 0; i < seed.length; i++) {
    hash ^= seed.charCodeAt(i);
    hash = Math.imul(hash, 0x01000193);
  }
  const fraction = (hash >>> 0) / 0x100000000;
  return -Number((fraction * periodSeconds).toFixed(3));
}
