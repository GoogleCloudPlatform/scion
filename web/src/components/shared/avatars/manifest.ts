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
 * Unified declarative avatar pack manifest contract (format_version: 1),
 * defense-in-depth client validator, and runtime pack registry for built-in
 * Pocket Bots, imported portable family packs, and template-bundled portraits.
 */

import { apiFetch } from '../../../client/api.js';
import { POCKET_BOT_BODIES, POCKET_BOT_BODY_IDS } from './pocket-bots.js';
import { POCKET_BOT_FINISHES, POCKET_BOT_FINISH_IDS } from './pocket-bots-palettes.js';
import type {
  AvatarFinishPalette,
  AvatarGesturePreset,
  AvatarGradientStop,
  PaintRef,
  PocketBotBodyDefinition,
  PocketBotExpression,
  SvgPrimitive,
} from './types.js';

export const AVATAR_PACK_FORMAT_VERSION = 1;

export type AvatarPackKind = 'family' | 'portrait';

export interface WireAvatarPrimitive {
  kind: 'path' | 'rect' | 'circle' | 'line-path' | 'mirror';
  detail?: boolean;
  hero_only?: boolean;
  flat_only?: boolean;
  part?: string;
  mirror_part?: string;
  d?: string;
  x?: number;
  y?: number;
  width?: number;
  height?: number;
  rx?: number;
  cx?: number;
  cy?: number;
  r?: number;
  fill?: string;
  stroke?: string;
  stroke_width?: number;
  opacity?: number;
  primitives?: WireAvatarPrimitive[];
}

export interface WireAvatarPalette {
  id: string;
  label: string;
  light: string;
  enamel: string;
  shadow: string;
  rim: string;
  eyes: string;
  gradients?: Record<string, AvatarGradientStop[]>;
}

export interface WireAvatarFace {
  x: number;
  y: number;
  width: number;
  height: number;
  rx: number;
  panel?: 'visor' | 'none';
  pigment?: PaintRef;
}

export interface WireAvatarGesture {
  part: string;
  preset: AvatarGesturePreset;
  origin: string;
  summary?: string;
}

export interface WireAvatarBody {
  id: string;
  name: string;
  default_palette: string;
  description?: string;
  expression: PocketBotExpression;
  pale?: boolean;
  face: WireAvatarFace;
  shell: WireAvatarPrimitive[];
  back_accessories?: WireAvatarPrimitive[];
  front_accessories?: WireAvatarPrimitive[];
  hero_layers?: WireAvatarPrimitive[];
  gesture?: WireAvatarGesture;
}

export interface AvatarPackManifest {
  format_version: number;
  pack_id: string;
  content_version: string;
  kind?: AvatarPackKind;
  display_name: string;
  description?: string;
  author: string;
  license: string;
  credits?: string;
  palettes: WireAvatarPalette[];
  bodies: WireAvatarBody[];
}

export interface InstalledAvatarPack {
  packId: string;
  contentVersion: string;
  formatVersion: number;
  kind: AvatarPackKind;
  displayName: string;
  description?: string;
  author?: string;
  license?: string;
  contentHash: string;
  builtin: boolean;
  bodies: string[];
  palettes: string[];
  manifest?: AvatarPackManifest;
}

export interface AvatarPackValidationIssue {
  path: string;
  code: string;
  message: string;
}

export interface AvatarPackStageResult {
  valid: boolean;
  stageId?: string;
  contentHash?: string;
  duplicate?: boolean;
  conflict?: boolean;
  manifest?: AvatarPackManifest;
  errors?: AvatarPackValidationIssue[];
}

export interface TemplateAvatarPreview {
  mode: 'portrait' | 'pack_ref';
  resolved?: {
    family: string;
    version: string;
    body: string;
    palette: string;
  };
  manifest?: AvatarPackManifest;
  warnings?: string[];
  hubOff?: boolean;
}

const SLUG_RE = /^[a-z0-9][a-z0-9-]{0,63}$/;
const HEX_COLOR_RE = /^#[0-9a-fA-F]{6}$/;
const SVG_PATH_RE = /^[MmLlHhVvCcSsQqTtAaZz0-9., \t\n\r+-]+$/;
const GESTURE_ORIGIN_RE = /^-?[0-9]+(?:\.[0-9]+)?px -?[0-9]+(?:\.[0-9]+)?px$/;
const ALLOWED_PAINTS = new Set<string>([
  '@case',
  '@trim',
  '@glass',
  '@light',
  '@lamp',
  'light',
  'enamel',
  'shadow',
  'rim',
  'eyes',
  'metal',
  'lamp',
  'highlight',
]);
const ALLOWED_EXPRESSIONS = new Set<string>(['round', 'square', 'smile', 'lens']);
const ALLOWED_GESTURES = new Set<string>([
  'antenna-flex',
  'cap-bob',
  'feeler-wiggle',
  'ear-pop',
  'antenna-whip',
  'bell-swing',
  'fins-fan',
  'dish-ping',
  'thruster-flare',
  'crest-pulse',
  'ear-tilt',
  'handle-rock',
  'beacon-glow',
  'ear-perk',
  'brim-nod',
  'rotor-spin',
  'tail-flutter',
  'boom-bounce',
  'periscope-bob',
  'claw-snip',
]);

function isSafePaint(val: string | undefined, allowNone: boolean): val is PaintRef {
  if (!val) return false;
  if (allowNone && val === 'none') return true;
  return ALLOWED_PAINTS.has(val);
}

function convertPrimitive(p: WireAvatarPrimitive, depth = 0): SvgPrimitive | null {
  if (!p || typeof p !== 'object' || depth > 3) return null;
  const base = {
    ...(p.detail ? { detail: true } : {}),
    ...(p.hero_only ? { heroOnly: true } : {}),
    ...(p.flat_only ? { flatOnly: true } : {}),
    ...(p.part && SLUG_RE.test(p.part) ? { part: p.part } : {}),
  };

  switch (p.kind) {
    case 'path': {
      if (
        typeof p.d !== 'string' ||
        !p.d.trim() ||
        !SVG_PATH_RE.test(p.d) ||
        !isSafePaint(p.fill, true)
      ) {
        return null;
      }
      return {
        ...base,
        kind: 'path',
        d: p.d,
        fill: p.fill as PaintRef | 'none',
        ...(p.stroke && isSafePaint(p.stroke, false) ? { stroke: p.stroke } : {}),
        ...(typeof p.stroke_width === 'number' && Number.isFinite(p.stroke_width)
          ? { strokeWidth: p.stroke_width }
          : {}),
        ...(typeof p.opacity === 'number' && Number.isFinite(p.opacity)
          ? { opacity: p.opacity }
          : {}),
      };
    }
    case 'rect': {
      if (
        !Number.isFinite(p.x) ||
        !Number.isFinite(p.y) ||
        !Number.isFinite(p.width) ||
        !Number.isFinite(p.height) ||
        !Number.isFinite(p.rx) ||
        !isSafePaint(p.fill, true)
      ) {
        return null;
      }
      return {
        ...base,
        kind: 'rect',
        x: p.x as number,
        y: p.y as number,
        width: p.width as number,
        height: p.height as number,
        rx: p.rx as number,
        fill: p.fill as PaintRef | 'none',
        ...(p.stroke && isSafePaint(p.stroke, false) ? { stroke: p.stroke } : {}),
        ...(typeof p.stroke_width === 'number' && Number.isFinite(p.stroke_width)
          ? { strokeWidth: p.stroke_width }
          : {}),
        ...(typeof p.opacity === 'number' && Number.isFinite(p.opacity)
          ? { opacity: p.opacity }
          : {}),
      };
    }
    case 'circle': {
      if (
        !Number.isFinite(p.cx) ||
        !Number.isFinite(p.cy) ||
        !Number.isFinite(p.r) ||
        !isSafePaint(p.fill, true)
      ) {
        return null;
      }
      return {
        ...base,
        kind: 'circle',
        cx: p.cx as number,
        cy: p.cy as number,
        r: p.r as number,
        fill: p.fill as PaintRef | 'none',
        ...(p.stroke && isSafePaint(p.stroke, false) ? { stroke: p.stroke } : {}),
        ...(typeof p.stroke_width === 'number' && Number.isFinite(p.stroke_width)
          ? { strokeWidth: p.stroke_width }
          : {}),
        ...(typeof p.opacity === 'number' && Number.isFinite(p.opacity)
          ? { opacity: p.opacity }
          : {}),
      };
    }
    case 'line-path': {
      if (
        typeof p.d !== 'string' ||
        !p.d.trim() ||
        !SVG_PATH_RE.test(p.d) ||
        !isSafePaint(p.stroke, false) ||
        typeof p.stroke_width !== 'number' ||
        !Number.isFinite(p.stroke_width)
      ) {
        return null;
      }
      return {
        ...base,
        kind: 'line-path',
        d: p.d,
        stroke: p.stroke,
        strokeWidth: p.stroke_width,
        ...(typeof p.opacity === 'number' && Number.isFinite(p.opacity)
          ? { opacity: p.opacity }
          : {}),
      };
    }
    case 'mirror': {
      if (!Array.isArray(p.primitives) || p.primitives.length === 0) return null;
      const children = p.primitives
        .map((c) => convertPrimitive(c, depth + 1))
        .filter((c): c is SvgPrimitive => c !== null);
      if (children.length === 0) return null;
      return {
        ...base,
        kind: 'mirror',
        primitives: children,
        ...(p.mirror_part && SLUG_RE.test(p.mirror_part) ? { mirrorPart: p.mirror_part } : {}),
      };
    }
    default:
      return null;
  }
}

export interface CompiledAvatarPack {
  packId: string;
  contentVersion: string;
  kind: AvatarPackKind;
  displayName: string;
  builtin: boolean;
  bodyIds: string[];
  paletteIds: string[];
  bodies: Record<string, PocketBotBodyDefinition>;
  palettes: Record<string, AvatarFinishPalette>;
}

/**
 * Compile and defense-in-depth sanitize a declarative `AvatarPackManifest` into
 * renderer-ready body and palette definitions. Returns `null` if the manifest
 * fails core safety or structural checks.
 */
export function compileAvatarPackManifest(
  manifest: AvatarPackManifest | null | undefined,
  builtin = false
): CompiledAvatarPack | null {
  if (!manifest || manifest.format_version !== AVATAR_PACK_FORMAT_VERSION) {
    return null;
  }
  if (!SLUG_RE.test(manifest.pack_id) || !manifest.content_version) {
    return null;
  }
  if (!Array.isArray(manifest.palettes) || manifest.palettes.length === 0) {
    return null;
  }
  if (!Array.isArray(manifest.bodies) || manifest.bodies.length === 0) {
    return null;
  }

  const palettes: Record<string, AvatarFinishPalette> = {};
  const paletteIds: string[] = [];
  for (const p of manifest.palettes) {
    if (
      !SLUG_RE.test(p.id) ||
      !HEX_COLOR_RE.test(p.light) ||
      !HEX_COLOR_RE.test(p.enamel) ||
      !HEX_COLOR_RE.test(p.shadow) ||
      !HEX_COLOR_RE.test(p.rim) ||
      !HEX_COLOR_RE.test(p.eyes)
    ) {
      return null;
    }
    let safeGradients: Record<string, AvatarGradientStop[]> | undefined;
    if (p.gradients) {
      safeGradients = {};
      for (const [role, stops] of Object.entries(p.gradients)) {
        if (!Array.isArray(stops) || stops.length < 2) {
          return null;
        }
        const cleaned: AvatarGradientStop[] = [];
        for (const st of stops) {
          if (
            typeof st.offset !== 'number' ||
            !Number.isFinite(st.offset) ||
            st.offset < 0 ||
            st.offset > 1 ||
            !HEX_COLOR_RE.test(st.color)
          ) {
            return null;
          }
          cleaned.push({
            offset: st.offset,
            color: st.color,
            ...(typeof st.opacity === 'number' && Number.isFinite(st.opacity)
              ? { opacity: Math.min(1, Math.max(0, st.opacity)) }
              : {}),
          });
        }
        safeGradients[role] = cleaned;
      }
    }
    palettes[p.id] = {
      id: p.id,
      label: p.label || p.id,
      light: p.light,
      enamel: p.enamel,
      shadow: p.shadow,
      rim: p.rim,
      eyes: p.eyes,
      ...(safeGradients ? { gradients: safeGradients } : {}),
    };
    paletteIds.push(p.id);
  }

  const bodies: Record<string, PocketBotBodyDefinition> = {};
  const bodyIds: string[] = [];
  for (const b of manifest.bodies) {
    if (
      !SLUG_RE.test(b.id) ||
      !palettes[b.default_palette] ||
      !ALLOWED_EXPRESSIONS.has(b.expression)
    ) {
      return null;
    }
    const shell = (b.shell || [])
      .map((prim) => convertPrimitive(prim))
      .filter((prim): prim is SvgPrimitive => prim !== null);
    if (shell.length === 0) {
      return null;
    }
    const backAccessories = (b.back_accessories || [])
      .map((prim) => convertPrimitive(prim))
      .filter((prim): prim is SvgPrimitive => prim !== null);
    const frontAccessories = (b.front_accessories || [])
      .map((prim) => convertPrimitive(prim))
      .filter((prim): prim is SvgPrimitive => prim !== null);
    const heroLayers = (b.hero_layers || [])
      .map((prim) => convertPrimitive(prim))
      .filter((prim): prim is SvgPrimitive => prim !== null);

    let gesture: PocketBotBodyDefinition['gesture'];
    if (
      b.gesture &&
      SLUG_RE.test(b.gesture.part) &&
      ALLOWED_GESTURES.has(b.gesture.preset) &&
      GESTURE_ORIGIN_RE.test(b.gesture.origin)
    ) {
      gesture = {
        part: b.gesture.part,
        preset: b.gesture.preset,
        origin: b.gesture.origin,
        summary: b.gesture.summary || '',
      };
    }

    bodies[b.id] = {
      id: b.id,
      name: b.name || b.id,
      defaultFinish: b.default_palette,
      description: b.description || '',
      expression: b.expression,
      pale: Boolean(b.pale),
      face: {
        x: b.face.x,
        y: b.face.y,
        width: b.face.width,
        height: b.face.height,
        rx: b.face.rx,
        ...(b.face.panel === 'none' || b.face.panel === 'visor' ? { panel: b.face.panel } : {}),
        ...(b.face.pigment && isSafePaint(b.face.pigment, false)
          ? { pigment: b.face.pigment }
          : {}),
      },
      shell,
      backAccessories,
      frontAccessories,
      ...(heroLayers.length > 0 ? { heroLayers } : {}),
      ...(gesture ? { gesture } : {}),
    };
    bodyIds.push(b.id);
  }

  return {
    packId: manifest.pack_id,
    contentVersion: manifest.content_version,
    kind: manifest.kind === 'portrait' ? 'portrait' : 'family',
    displayName: manifest.display_name || manifest.pack_id,
    builtin,
    bodyIds,
    paletteIds,
    bodies,
    palettes,
  };
}

// ---------------------------------------------------------------------------
// Runtime Dynamic Pack Registry
// ---------------------------------------------------------------------------

const builtinPocketBotsCompiled: CompiledAvatarPack = {
  packId: 'pocket-bots',
  contentVersion: '1',
  kind: 'family',
  displayName: 'Pocket Bots',
  builtin: true,
  bodyIds: [...POCKET_BOT_BODY_IDS],
  paletteIds: [...POCKET_BOT_FINISH_IDS],
  bodies: POCKET_BOT_BODIES,
  palettes: POCKET_BOT_FINISHES,
};

const installedByKey = new Map<string, CompiledAvatarPack>([
  ['pocket-bots@1', builtinPocketBotsCompiled],
]);
const latestByPackId = new Map<string, CompiledAvatarPack>([
  ['pocket-bots', builtinPocketBotsCompiled],
]);
let catalogMetaList: InstalledAvatarPack[] = [
  {
    packId: 'pocket-bots',
    contentVersion: '1',
    formatVersion: 1,
    kind: 'family',
    displayName: 'Pocket Bots',
    author: 'Scion',
    license: 'Apache-2.0',
    contentHash: 'builtin',
    builtin: true,
    bodies: [...POCKET_BOT_BODY_IDS],
    palettes: [...POCKET_BOT_FINISH_IDS],
  },
];

let catalogLoadPromise: Promise<void> | null = null;
let catalogLoaded = false;
const catalogListeners = new Set<() => void>();

function compareVersions(a: string, b: string): number {
  const [aCore, aPre = ''] = a.split('-');
  const [bCore, bPre = ''] = b.split('-');
  const aParts = aCore.split('.').map((n) => parseInt(n, 10) || 0);
  const bParts = bCore.split('.').map((n) => parseInt(n, 10) || 0);
  const len = Math.max(aParts.length, bParts.length);
  for (let i = 0; i < len; i++) {
    const av = aParts[i] ?? 0;
    const bv = bParts[i] ?? 0;
    if (av !== bv) return av < bv ? -1 : 1;
  }
  if (!aPre && bPre) return 1;
  if (aPre && !bPre) return -1;
  return aPre.localeCompare(bPre);
}

function notifyCatalogListeners(): void {
  for (const fn of catalogListeners) {
    try {
      fn();
    } catch {
      // Ignore listener errors.
    }
  }
}

export function subscribeAvatarCatalog(listener: () => void): () => void {
  catalogListeners.add(listener);
  return () => {
    catalogListeners.delete(listener);
  };
}

/**
 * Register a compiled custom avatar pack in the client registry (used when
 * hydrating from `/api/v1/avatars/catalog` and in tests).
 */
export function registerAvatarPackManifest(
  manifest: AvatarPackManifest
): CompiledAvatarPack | null {
  const compiled = compileAvatarPackManifest(manifest, manifest.pack_id === 'pocket-bots');
  if (!compiled) return null;
  const key = `${compiled.packId}@${compiled.contentVersion}`;
  installedByKey.set(key, compiled);
  const prev = latestByPackId.get(compiled.packId);
  if (!prev || compareVersions(compiled.contentVersion, prev.contentVersion) >= 0) {
    latestByPackId.set(compiled.packId, compiled);
  }
  notifyCatalogListeners();
  return compiled;
}

/** Reset dynamic packs back to built-in Pocket Bots only (for test isolation). */
export function resetAvatarPackRegistry(): void {
  installedByKey.clear();
  installedByKey.set('pocket-bots@1', builtinPocketBotsCompiled);
  latestByPackId.clear();
  latestByPackId.set('pocket-bots', builtinPocketBotsCompiled);
  catalogMetaList = [
    {
      packId: 'pocket-bots',
      contentVersion: '1',
      formatVersion: 1,
      kind: 'family',
      displayName: 'Pocket Bots',
      author: 'Scion',
      license: 'Apache-2.0',
      contentHash: 'builtin',
      builtin: true,
      bodies: [...POCKET_BOT_BODY_IDS],
      palettes: [...POCKET_BOT_FINISH_IDS],
    },
  ];
  catalogLoaded = false;
  catalogLoadPromise = null;
  notifyCatalogListeners();
}

export function getCompiledAvatarPack(packId: string, version?: string): CompiledAvatarPack | null {
  if (!packId) return null;
  if (version) {
    const exact = installedByKey.get(`${packId}@${version}`);
    if (exact) return exact;
  }
  return latestByPackId.get(packId) ?? null;
}

export function getInstalledAvatarPacks(): readonly InstalledAvatarPack[] {
  return catalogMetaList;
}

export function getInstalledFamilyPacks(): CompiledAvatarPack[] {
  const out: CompiledAvatarPack[] = [];
  for (const pack of latestByPackId.values()) {
    if (pack.kind === 'family') {
      out.push(pack);
    }
  }
  out.sort((a, b) => {
    if (a.packId === 'pocket-bots') return -1;
    if (b.packId === 'pocket-bots') return 1;
    return a.packId.localeCompare(b.packId);
  });
  return out;
}

export function applyAvatarCatalogPayload(packs: InstalledAvatarPack[]): void {
  installedByKey.clear();
  installedByKey.set('pocket-bots@1', builtinPocketBotsCompiled);
  latestByPackId.clear();
  latestByPackId.set('pocket-bots', builtinPocketBotsCompiled);
  catalogMetaList = Array.isArray(packs) ? packs : [];

  for (const entry of catalogMetaList) {
    if (entry.builtin && entry.packId === 'pocket-bots') {
      continue;
    }
    if (entry.manifest) {
      const compiled = compileAvatarPackManifest(entry.manifest, false);
      if (compiled) {
        installedByKey.set(`${compiled.packId}@${compiled.contentVersion}`, compiled);
        const prev = latestByPackId.get(compiled.packId);
        if (!prev || compareVersions(compiled.contentVersion, prev.contentVersion) >= 0) {
          latestByPackId.set(compiled.packId, compiled);
        }
      }
    }
  }
  catalogLoaded = true;
  notifyCatalogListeners();
}

/**
 * Fetch the Hub's installed avatar pack catalog once (coalescing concurrent
 * callers). Safe to call from any authenticated UI surface.
 */
export function ensureAvatarCatalogLoaded(): Promise<void> {
  if (catalogLoaded) {
    return Promise.resolve();
  }
  if (!catalogLoadPromise) {
    catalogLoadPromise = refreshAvatarCatalog().finally(() => {
      catalogLoadPromise = null;
    });
  }
  return catalogLoadPromise;
}

/** Force-refresh the installed avatar pack catalog from the Hub. */
export async function refreshAvatarCatalog(): Promise<void> {
  try {
    const resp = await apiFetch('/api/v1/avatars/catalog');
    if (!resp.ok) return;
    const data = (await resp.json()) as { packs?: InstalledAvatarPack[] };
    if (Array.isArray(data.packs)) {
      applyAvatarCatalogPayload(data.packs);
    }
  } catch {
    // Non-fatal: built-in Pocket Bots remain available offline/on error.
  }
}
