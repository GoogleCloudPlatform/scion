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

export { ScionAgentAvatar, resolveAvatarVariant } from './agent-avatar.js';
export { computePhaseOffset } from './phase-offset.js';
export {
  resolveRenderableAvatar,
  resolveAgentAvatarState,
  isHubAvatarMotionEnabled,
  isTerminalAvatarBurstState,
  type AgentAvatarStateInput,
  type AgentAvatarStateOptions,
} from './resolve.js';
export {
  AVATAR_PACK_FORMAT_VERSION,
  applyAvatarCatalogPayload,
  compileAvatarPackManifest,
  ensureAvatarCatalogLoaded,
  getCompiledAvatarPack,
  getInstalledAvatarPacks,
  getInstalledFamilyPacks,
  refreshAvatarCatalog,
  registerAvatarPackManifest,
  resetAvatarPackRegistry,
  subscribeAvatarCatalog,
  type AvatarPackKind,
  type AvatarPackManifest,
  type AvatarPackStageResult,
  type AvatarPackValidationIssue,
  type CompiledAvatarPack,
  type InstalledAvatarPack,
  type TemplateAvatarPreview,
} from './manifest.js';
export {
  POCKET_BOT_BODIES,
  POCKET_BOT_BODY_IDS,
  getPocketBotBody,
  isPocketBotBodyId,
} from './pocket-bots.js';
export {
  POCKET_BOT_FINISHES,
  POCKET_BOT_FINISH_IDS,
  POCKET_BOT_MATERIALS,
  getPocketBotFinish,
  isPocketBotFinishId,
} from './pocket-bots-palettes.js';
export {
  POCKET_BOT_CATALOG,
  POCKET_BOTS_FAMILY_ID,
  SAMPLE_AGENT_ASSIGNMENTS,
  type PocketBotCatalogEntry,
  type SampleAgentAvatarFixture,
} from './pocket-bots-fixture.js';
export type {
  AgentAvatarAssignment,
  AvatarFamilyId,
  AvatarFinishPalette,
  AvatarGesturePreset,
  AvatarPlacement,
  AvatarRailState,
  AvatarVariant,
  CirclePrimitive,
  LinePathPrimitive,
  MirrorPrimitive,
  PaintRef,
  PathPrimitive,
  PocketBotBodyDefinition,
  PocketBotBodyId,
  PocketBotExpression,
  PocketBotFaceGeometry,
  PocketBotFinishId,
  PocketBotGestureBinding,
  RectPrimitive,
  SvgPrimitive,
} from './types.js';
