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
import type { AgentAvatarAssignment } from './types.js';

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
