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
 * Runtime adapter mapping the canonical Hub API shape
 * (`ResolvedAgentAvatar`: `{ family, version, body, palette }`) to the
 * `<scion-agent-avatar>` renderer props (`family`, `version`, `body`, `finish`).
 *
 * Supports built-in Pocket Bots as well as dynamically loaded portable family
 * packs and template-bundled single portraits.
 */

import type { ResolvedAgentAvatar } from '../../../shared/types.js';
import { getBranding } from '../../../client/branding.js';
import {
  compileAvatarPackManifest,
  ensureAvatarCatalogLoaded,
  getCompiledAvatarPack,
  type AvatarPackManifest,
} from './manifest.js';
import type { AgentAvatarAssignment, AvatarRailState } from './types.js';

export interface AgentAvatarStateInput {
  readonly phase?: string | null;
  readonly activity?: string | null;
}

const ERROR_STATUSES = new Set([
  'error',
  'crashed',
  'harness_error',
  'limits_exceeded',
  'quota_exhausted',
  'degenerate_output',
  'stalled',
]);

const WAITING_STATUSES = new Set(['waiting_for_input', 'blocked']);

const STATIC_SETTLED_PHASES = new Set(['stopped', 'offline', 'created']);

const STATIC_SETTLED_ACTIVITIES = new Set(['completed', 'stopped', 'offline', 'created']);

const ACTIVE_ACTIVITIES = new Set(['working', 'thinking', 'executing', 'initializing']);

const ACTIVE_PHASES = new Set(['provisioning', 'cloning', 'starting']);

export interface AgentAvatarStateOptions {
  /**
   * When true, matches the animated rail motion contract: running non-settled
   * agents rest in `'idle'` and enter `'active'` only while `isActivityBurst`
   * is true. When false (default), active activities map directly to the
   * static `'active'` alert-eyes pose.
   */
  readonly animated?: boolean;
  /** True during a short post-transition activity burst window (e.g. 3s). */
  readonly isActivityBurst?: boolean;
}

const TERMINAL_BURST_STATUSES = new Set([
  'blocked',
  'completed',
  'idle',
  'stalled',
  'error',
  'crashed',
  'waiting_for_input',
  'limits_exceeded',
  'harness_error',
  'quota_exhausted',
  'degenerate_output',
  'offline',
  'stopped',
  'suspended',
]);

/**
 * Report whether an agent's current `(phase, activity)` represents a settled or
 * terminal state that should stop (rather than start) an activity burst.
 */
export function isTerminalAvatarBurstState(
  agent: AgentAvatarStateInput | null | undefined
): boolean {
  if (!agent) {
    return true;
  }
  const phase = (agent.phase || '').toLowerCase();
  const activity = (agent.activity || '').toLowerCase();
  if (phase === 'running' && activity) {
    return TERMINAL_BURST_STATUSES.has(activity);
  }
  return TERMINAL_BURST_STATUSES.has(phase) || TERMINAL_BURST_STATUSES.has(activity);
}

/**
 * Resolve an agent's live visual avatar pose state from its phase and activity.
 *
 * Precedence:
 * 1. Error (`phase === 'error'` or error activity) -> `'error'`
 * 2. Suspended (`phase === 'suspended'`) -> `'suspended'`
 * 3. Settled non-running phase (`stopped`, `offline`, `created`) -> `'static'`
 * 4. Waiting (`waiting_for_input`, `blocked`) -> `'waiting'`
 * 5. Completed/settled activity -> `'static'`
 * 6. Animated mode: `'active'` only while `isActivityBurst` is true, else `'idle'`
 * 7. Static mode: `'active'` for active activities/launch phases, else `'idle'`
 */
export function resolveAgentAvatarState(
  agent: AgentAvatarStateInput | null | undefined,
  options: AgentAvatarStateOptions = {}
): AvatarRailState {
  if (!agent) {
    return 'static';
  }
  const phase = (agent.phase || '').toLowerCase();
  const activity = (agent.activity || '').toLowerCase();

  if (phase === 'error' || ERROR_STATUSES.has(activity)) {
    return 'error';
  }
  if (phase === 'suspended') {
    return 'suspended';
  }
  if (STATIC_SETTLED_PHASES.has(phase)) {
    return 'static';
  }
  if (WAITING_STATUSES.has(activity)) {
    return 'waiting';
  }
  if (STATIC_SETTLED_ACTIVITIES.has(activity)) {
    return 'static';
  }
  if (options.animated) {
    if (options.isActivityBurst) {
      return 'active';
    }
    if (!phase && !activity) {
      return 'static';
    }
    return 'idle';
  }
  if (ACTIVE_ACTIVITIES.has(activity) || ACTIVE_PHASES.has(phase)) {
    return 'active';
  }
  if (!phase && !activity) {
    return 'static';
  }
  return 'idle';
}

/**
 * Resolve a Hub-supplied `ResolvedAgentAvatar` into a renderable assignment
 * for `<scion-agent-avatar>`. Returns `null` when the avatar is absent or
 * belongs to an uninstalled/unsupported pack/body so callers cleanly fall back
 * to the existing icon or initials UI.
 */
export function resolveRenderableAvatar(
  avatar: ResolvedAgentAvatar | null | undefined
): AgentAvatarAssignment | null {
  if (!avatar || !avatar.family || !avatar.body) {
    return null;
  }
  if (avatar.manifest) {
    const inlinePack = compileAvatarPackManifest(avatar.manifest as AvatarPackManifest);
    if (!inlinePack) {
      return null;
    }
    const bodyDef = inlinePack.bodies[avatar.body] ?? inlinePack.bodies[inlinePack.bodyIds[0]];
    if (!bodyDef) {
      return null;
    }
    const finish =
      avatar.palette && inlinePack.palettes[avatar.palette]
        ? avatar.palette
        : bodyDef.defaultFinish;
    return {
      family: inlinePack.packId,
      version: inlinePack.contentVersion,
      body: bodyDef.id,
      finish,
      manifest: avatar.manifest,
    };
  }
  const pack = getCompiledAvatarPack(avatar.family, avatar.version);
  if (!pack) {
    // Trigger background catalog hydration when an installed custom pack is
    // referenced before the catalog has loaded.
    if (avatar.family !== 'pocket-bots') {
      void ensureAvatarCatalogLoaded();
    }
    return null;
  }
  const bodyDef = pack.bodies[avatar.body];
  if (!bodyDef) {
    return null;
  }
  const finish =
    avatar.palette && pack.palettes[avatar.palette] ? avatar.palette : bodyDef.defaultFinish;
  return {
    family: pack.packId,
    ...(pack.packId !== 'pocket-bots' || pack.contentVersion !== '1'
      ? { version: pack.contentVersion }
      : {}),
    body: bodyDef.id,
    finish,
  };
}

/**
 * Report whether the Hub's global `agent_avatar_motion` setting allows rail
 * avatar animations. Defaults to `true` unless explicitly `'disabled'`.
 */
export function isHubAvatarMotionEnabled(): boolean {
  return getBranding()?.agentAvatarMotion !== 'disabled';
}
