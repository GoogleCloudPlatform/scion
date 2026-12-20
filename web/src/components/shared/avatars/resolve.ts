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
 * Runtime adapter mapping Phase 2's canonical Hub API shape
 * (`ResolvedAgentAvatar`: `{ family, version, body, palette }`) to the
 * `<scion-agent-avatar>` renderer props (`family`, `body`, `finish`).
 *
 * Kept free of fixture/catalog data so importing it in production pages does
 * not bloat the main bundle.
 */

import type { ResolvedAgentAvatar } from '../../../shared/types.js';
import { getBranding } from '../../../client/branding.js';
import { isPocketBotBodyId, POCKET_BOT_BODIES } from './pocket-bots.js';
import { isPocketBotFinishId } from './pocket-bots-palettes.js';
import type { AgentAvatarAssignment, PocketBotFinishId } from './types.js';

/**
 * Resolve a Hub-supplied `ResolvedAgentAvatar` into a renderable assignment
 * for `<scion-agent-avatar>`. Returns `null` when the avatar is absent or
 * belongs to an unsupported family/body so callers cleanly fall back to the
 * existing icon or initials UI.
 */
export function resolveRenderableAvatar(
  avatar: ResolvedAgentAvatar | null | undefined
): AgentAvatarAssignment | null {
  if (!avatar || avatar.family !== 'pocket-bots') {
    return null;
  }
  if (!isPocketBotBodyId(avatar.body)) {
    return null;
  }
  const finish: PocketBotFinishId = isPocketBotFinishId(avatar.palette)
    ? avatar.palette
    : POCKET_BOT_BODIES[avatar.body].defaultFinish;
  return {
    family: 'pocket-bots',
    body: avatar.body,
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
