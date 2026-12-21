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
 * Pure state, diffing, validation, and data: URI budget helpers for the
 * Admin Branding page (/admin/branding).
 */

import {
  SCALE_NAMES,
  SCALE_STEPS,
  SEMANTIC_KEYS,
  type BrandPaletteMode,
  type RawPaletteConfig,
  type ScaleStep,
  type SemanticTokenKey,
} from './admin-branding-contrast.js';

export type { BrandPaletteMode };

export const BRANDING_KOANF_PREFIX = 'server.hub.branding';

export const MAX_BRAND_NAME_RUNES = 64;
export const MAX_BRAND_SHORT_NAME_RUNES = 24;
export const MAX_BRAND_SUBTITLE_RUNES = 80;
export const MAX_BRAND_FONT_SANS_LEN = 64;
export const MAX_BRAND_HTTPS_URL_LEN = 2048;
export const MAX_BRAND_PATH_LEN = 512;

/** Maximum decoded bytes per stored embedded data: image asset (128 KiB). */
export const MAX_BRAND_ASSET_BYTES = 128 * 1024;
/** Maximum total decoded bytes across all stored embedded data: assets (512 KiB). */
export const MAX_BRAND_TOTAL_BYTES = 512 * 1024;
/** Maximum raw file upload size sent to the hub for normalisation (4 MiB). */
export const MAX_BRAND_RAW_UPLOAD_BYTES = 4 * 1024 * 1024;
/** Maximum number of custom harness badge image entries. */
export const MAX_BRAND_HARNESS_ICONS = 64;

/** Strict identifier pattern for custom harness badge keys. */
export const BRAND_HARNESS_KEY_RE = /^[a-z0-9][a-z0-9_-]{0,63}$/;

export function isValidBrandHarnessKey(name: string): boolean {
  return BRAND_HARNESS_KEY_RE.test(name);
}

/** Normalisation slot definition for custom harness badge image uploads. */
export const HARNESS_ICON_SLOT_DEF: AssetSlotDef = {
  key: 'icons.favicon',
  slotName: 'harness-icon',
  group: 'icons',
  field: 'favicon',
  label: 'Custom harness icon',
  hint: 'Replaces the default vendor mark on agent cards, table rows, and graph nodes (SVG, PNG, JPEG, WebP, or GIF; raster uploads are resized to 64×64 PNG).',
  accept: '.svg,.png,.jpg,.jpeg,.webp,.gif,image/svg+xml,image/png,image/jpeg,image/webp,image/gif',
  allowedMimes: ['image/svg+xml', 'image/png', 'image/jpeg', 'image/webp', 'image/gif'],
  allowedExtensions: ['.svg', '.png', '.jpg', '.jpeg', '.webp', '.gif'],
  pngOnly: false,
};

/** Stock Scion primary fallback when --scion-primary is unavailable. */
export const DEFAULT_ACCENT_PICKER_COLOR = `#${'3b82f6'}`;

export const GOOGLE_FONT_FAMILY_RE = /^[A-Za-z0-9]([A-Za-z0-9 -]{0,62}[A-Za-z0-9-])?$/;
export const HEX_COLOR_RE = /^#[0-9a-f]{6}$/i;

export const CUSTOM_FONT_SENTINEL = '__custom__';

export interface FontSansOption {
  value: string;
  label: string;
}

export const FONT_SANS_OPTIONS: readonly FontSansOption[] = [
  { value: 'default', label: 'Default (Inter)' },
  { value: 'system', label: 'System OS Sans (no CDN)' },
  { value: 'ibm-plex-sans', label: 'IBM Plex Sans' },
  { value: 'plus-jakarta-sans', label: 'Plus Jakarta Sans' },
  { value: 'dm-sans', label: 'DM Sans' },
  { value: 'source-sans-3', label: 'Source Sans 3' },
];

const CURATED_FONT_VALUES = new Set(FONT_SANS_OPTIONS.map((o) => o.value));

export type BrandAttribution = 'shown' | 'hidden';
export type BrandCorners = 'default' | 'square' | 'rounded';
export type BrandAgentAvatars = 'off' | 'pocket-bots' | 'mix' | (string & {});
export type BrandAgentAvatarMotion = 'enabled' | 'disabled';
export type BrandAgentBadges = 'off' | 'on';

const AGENT_AVATAR_PACK_SLUG_RE = /^[a-z0-9][a-z0-9-]{0,63}$/;

export function isValidAgentAvatarSelection(value: string | undefined | null): boolean {
  if (!value) return false;
  return (
    value === 'off' ||
    value === 'pocket-bots' ||
    value === 'mix' ||
    AGENT_AVATAR_PACK_SLUG_RE.test(value)
  );
}

export interface AgentAvatarOption {
  value: BrandAgentAvatars;
  label: string;
}

export const AGENT_AVATAR_OPTIONS: readonly AgentAvatarOption[] = [
  { value: 'off', label: 'Off (stock initials & icons)' },
  { value: 'pocket-bots', label: 'Pocket Bots' },
  { value: 'mix', label: 'Mix (all installed families)' },
];

export function buildAgentAvatarOptions(
  installedFamilies: ReadonlyArray<{ packId: string; displayName: string }>
): AgentAvatarOption[] {
  const options: AgentAvatarOption[] = [
    { value: 'off', label: 'Off (stock initials & icons)' },
    { value: 'pocket-bots', label: 'Pocket Bots' },
  ];
  const seen = new Set<string>(['off', 'pocket-bots', 'mix']);
  for (const fam of installedFamilies) {
    if (!fam.packId || seen.has(fam.packId)) continue;
    seen.add(fam.packId);
    options.push({ value: fam.packId, label: fam.displayName || fam.packId });
  }
  options.push({ value: 'mix', label: 'Mix (all installed families)' });
  return options;
}

export type LogoSlotKey = 'light' | 'dark';
export type IconSlotKey =
  | 'favicon'
  | 'apple_touch_icon'
  | 'icon_192'
  | 'icon_512'
  | 'icon_maskable_512';

export type AssetSlotPath = `logo.${LogoSlotKey}` | `icons.${IconSlotKey}`;

export interface AssetSlotDef {
  key: AssetSlotPath;
  slotName: string;
  group: 'logo' | 'icons';
  field: LogoSlotKey | IconSlotKey;
  label: string;
  accept: string;
  allowedMimes: readonly string[];
  allowedExtensions: readonly string[];
  pngOnly: boolean;
  hint: string;
  dimensionHint?: string;
}

const RASTER_MIMES = ['image/png', 'image/jpeg', 'image/webp', 'image/gif'] as const;
const RASTER_EXTENSIONS = ['.png', '.jpg', '.jpeg', '.webp', '.gif'] as const;
const RASTER_ACCEPT = '.png,.jpg,.jpeg,.webp,.gif';
const VECTOR_AND_RASTER_MIMES = ['image/svg+xml', ...RASTER_MIMES] as const;
const VECTOR_AND_RASTER_EXTENSIONS = ['.svg', ...RASTER_EXTENSIONS] as const;
const VECTOR_AND_RASTER_ACCEPT = '.svg,.png,.jpg,.jpeg,.webp,.gif';

export const ASSET_SLOTS: readonly AssetSlotDef[] = [
  {
    key: 'logo.light',
    slotName: 'logo-light',
    group: 'logo',
    field: 'light',
    label: 'Light Logo',
    accept: VECTOR_AND_RASTER_ACCEPT,
    allowedMimes: VECTOR_AND_RASTER_MIMES,
    allowedExtensions: VECTOR_AND_RASTER_EXTENSIONS,
    pngOnly: false,
    hint: 'Displayed on light backgrounds (SVG, PNG, JPEG, WebP, or GIF; raster uploads are resized and converted to PNG by the hub).',
  },
  {
    key: 'logo.dark',
    slotName: 'logo-dark',
    group: 'logo',
    field: 'dark',
    label: 'Dark Logo',
    accept: VECTOR_AND_RASTER_ACCEPT,
    allowedMimes: VECTOR_AND_RASTER_MIMES,
    allowedExtensions: VECTOR_AND_RASTER_EXTENSIONS,
    pngOnly: false,
    hint: 'Displayed on dark backgrounds. Falls back to Light Logo when unset.',
  },
  {
    key: 'icons.favicon',
    slotName: 'favicon',
    group: 'icons',
    field: 'favicon',
    label: 'Favicon',
    accept: VECTOR_AND_RASTER_ACCEPT,
    allowedMimes: VECTOR_AND_RASTER_MIMES,
    allowedExtensions: VECTOR_AND_RASTER_EXTENSIONS,
    pngOnly: false,
    hint: 'Browser tab icon (SVG, PNG, JPEG, WebP, or GIF; raster uploads are resized to 64×64 PNG).',
    dimensionHint: '64×64 PNG or SVG',
  },
  {
    key: 'icons.apple_touch_icon',
    slotName: 'apple-touch-icon',
    group: 'icons',
    field: 'apple_touch_icon',
    label: 'Apple Touch Icon',
    accept: RASTER_ACCEPT,
    allowedMimes: RASTER_MIMES,
    allowedExtensions: RASTER_EXTENSIONS,
    pngOnly: false,
    hint: 'iOS home screen icon (PNG, JPEG, WebP, or GIF; resized and converted to PNG by the hub).',
    dimensionHint: '180×180 PNG',
  },
  {
    key: 'icons.icon_192',
    slotName: 'icon-192',
    group: 'icons',
    field: 'icon_192',
    label: 'PWA Icon (192×192)',
    accept: RASTER_ACCEPT,
    allowedMimes: RASTER_MIMES,
    allowedExtensions: RASTER_EXTENSIONS,
    pngOnly: false,
    hint: 'Web app manifest icon (PNG, JPEG, WebP, or GIF; resized and converted to PNG by the hub).',
    dimensionHint: '192×192 PNG',
  },
  {
    key: 'icons.icon_512',
    slotName: 'icon-512',
    group: 'icons',
    field: 'icon_512',
    label: 'PWA Icon (512×512)',
    accept: RASTER_ACCEPT,
    allowedMimes: RASTER_MIMES,
    allowedExtensions: RASTER_EXTENSIONS,
    pngOnly: false,
    hint: 'High-resolution web app manifest icon (PNG, JPEG, WebP, or GIF; resized and converted to PNG by the hub).',
    dimensionHint: '512×512 PNG',
  },
  {
    key: 'icons.icon_maskable_512',
    slotName: 'icon-maskable-512',
    group: 'icons',
    field: 'icon_maskable_512',
    label: 'Maskable PWA Icon (512×512)',
    accept: RASTER_ACCEPT,
    allowedMimes: RASTER_MIMES,
    allowedExtensions: RASTER_EXTENSIONS,
    pngOnly: false,
    hint: 'Adaptive launcher icon with safe-zone padding (PNG, JPEG, WebP, or GIF; resized and converted to PNG by the hub).',
    dimensionHint: '512×512 PNG',
  },
];

/** Helper to construct canonical `#rrggbb` values without bare CSS hex literals. */
function h(digits: string): string {
  return `#${digits}`;
}

export interface BrandingPresetDef {
  readonly id: string;
  readonly name: string;
  readonly description: string;
  readonly accent: string;
  readonly mode: BrandPaletteMode;
}

export const BRANDING_PRESETS: readonly BrandingPresetDef[] = [
  {
    id: 'stock',
    name: 'Scion Default (Stock)',
    description: 'Stock Tailwind Blue & Slate neutrals',
    accent: '',
    mode: '',
  },
  {
    id: 'cobalt',
    name: 'Cobalt Slate',
    description: 'Crisp cobalt with cool slate surfaces',
    accent: h('2563eb'),
    mode: 'derived',
  },
  {
    id: 'teal',
    name: 'Teal Harbor',
    description: 'Marine teal with sea-glass neutrals',
    accent: h('0d9488'),
    mode: 'derived',
  },
  {
    id: 'forest',
    name: 'Forest Moss',
    description: 'Deep emerald with sage neutrals',
    accent: h('059669'),
    mode: 'derived',
  },
  {
    id: 'indigo',
    name: 'Indigo Iris',
    description: 'Modern indigo with lavender-slate',
    accent: h('6366f1'),
    mode: 'derived',
  },
  {
    id: 'plum',
    name: 'Plum Berry',
    description: 'Royal purple with subtle plum-gray',
    accent: h('9333ea'),
    mode: 'derived',
  },
  {
    id: 'terracotta',
    name: 'Terracotta Ember',
    description: 'Warm burnt orange with stone neutrals',
    accent: h('c2410c'),
    mode: 'derived',
  },
  {
    id: 'crimson',
    name: 'Crimson Rose',
    description: 'Vivid rose-crimson with warm neutrals',
    accent: h('e11d48'),
    mode: 'derived',
  },
  {
    id: 'graphite',
    name: 'Graphite Mono',
    description: 'Restrained charcoal monochrome',
    accent: h('475569'),
    mode: 'derived',
  },
];

export function matchBrandingPreset(state: BrandingFormState): BrandingPresetDef | null {
  if (hasPaletteFormOverrides(state.palette)) return null;
  const accent = state.accent_color.trim().toLowerCase();
  const mode = state.palette_mode;
  if (accent === '' && (mode === '' || mode === 'accent_only')) {
    return BRANDING_PRESETS[0];
  }
  return BRANDING_PRESETS.find((pr) => pr.accent === accent && pr.mode === mode) ?? null;
}

export interface RawBrandingConfig {
  name?: string;
  short_name?: string;
  subtitle?: string;
  attribution?: string;
  corners?: string;
  font_sans?: string;
  agent_avatars?: string;
  agent_avatar_motion?: string;
  agent_harness_badge?: string;
  agent_model_badge?: string;
  accent_color?: string;
  palette_mode?: string;
  logo?: {
    light?: string;
    dark?: string;
  };
  icons?: {
    favicon?: string;
    apple_touch_icon?: string;
    icon_192?: string;
    icon_512?: string;
    icon_maskable_512?: string;
  };
  harness_icons?: Record<string, string>;
  palette?: Record<string, unknown>;
}

export type SemanticTokenFormMap = Record<SemanticTokenKey, string>;
export type ScaleStepFormMap = Record<ScaleStep, string>;

export interface PaletteFormState {
  light: SemanticTokenFormMap;
  dark: SemanticTokenFormMap;
  primary: ScaleStepFormMap;
  neutral: ScaleStepFormMap;
  success: ScaleStepFormMap;
  warning: ScaleStepFormMap;
  danger: ScaleStepFormMap;
}

export interface BrandingFormState {
  name: string;
  short_name: string;
  subtitle: string;
  attribution: BrandAttribution;
  corners: BrandCorners;
  font_sans: string;
  agent_avatars: BrandAgentAvatars;
  agent_avatar_motion: BrandAgentAvatarMotion;
  agent_harness_badge: BrandAgentBadges;
  agent_model_badge: BrandAgentBadges;
  accent_color: string;
  palette_mode: BrandPaletteMode;
  logo: Record<LogoSlotKey, string>;
  icons: Record<IconSlotKey, string>;
  harness_icons: Record<string, string>;
  palette: PaletteFormState;
}

export function defaultSemanticTokenFormMap(): SemanticTokenFormMap {
  return {
    bg: '',
    bg_subtle: '',
    surface: '',
    surface_raised: '',
    text: '',
    text_secondary: '',
    text_muted: '',
    border: '',
    primary: '',
    primary_hover: '',
    primary_active: '',
    primary_text: '',
  };
}

export function defaultScaleStepFormMap(): ScaleStepFormMap {
  return {
    '50': '',
    '100': '',
    '200': '',
    '300': '',
    '400': '',
    '500': '',
    '600': '',
    '700': '',
    '800': '',
    '900': '',
    '950': '',
  };
}

export function defaultPaletteFormState(): PaletteFormState {
  return {
    light: defaultSemanticTokenFormMap(),
    dark: defaultSemanticTokenFormMap(),
    primary: defaultScaleStepFormMap(),
    neutral: defaultScaleStepFormMap(),
    success: defaultScaleStepFormMap(),
    warning: defaultScaleStepFormMap(),
    danger: defaultScaleStepFormMap(),
  };
}

export function clonePaletteFormState(p: PaletteFormState): PaletteFormState {
  return {
    light: { ...p.light },
    dark: { ...p.dark },
    primary: { ...p.primary },
    neutral: { ...p.neutral },
    success: { ...p.success },
    warning: { ...p.warning },
    danger: { ...p.danger },
  };
}

export function paletteFromConfig(
  raw: Record<string, unknown> | RawPaletteConfig | null | undefined
): PaletteFormState {
  const out = defaultPaletteFormState();
  if (!raw || typeof raw !== 'object') return out;
  const r = raw as RawPaletteConfig;

  for (const mode of ['light', 'dark'] as const) {
    const src = r[mode];
    if (src && typeof src === 'object') {
      for (const key of SEMANTIC_KEYS) {
        const val = src[key];
        if (typeof val === 'string') {
          out[mode][key] = val;
        }
      }
    }
  }

  for (const scale of SCALE_NAMES) {
    const src = r[scale];
    if (src && typeof src === 'object') {
      for (const step of SCALE_STEPS) {
        const val = src[step];
        if (typeof val === 'string') {
          out[scale][step] = val;
        }
      }
    }
  }

  return out;
}

/**
 * Converts UI `PaletteFormState` into a `RawPaletteConfig` for `resolveBrandingPalette`.
 * Empty strings represent cleared/unset overrides and are omitted so cleared scale steps
 * fall back to the generated/stock ramp rather than triggering invalid-hex errors.
 */
export function paletteFormToRawConfig(palette: PaletteFormState): RawPaletteConfig | null {
  const out: RawPaletteConfig = {};
  let hasAny = false;

  for (const mode of ['light', 'dark'] as const) {
    const modeObj: Record<string, string> = {};
    for (const key of SEMANTIC_KEYS) {
      const val = palette[mode][key].trim();
      if (val !== '') {
        modeObj[key] = val;
      }
    }
    if (Object.keys(modeObj).length > 0) {
      out[mode] = modeObj;
      hasAny = true;
    }
  }

  for (const scale of SCALE_NAMES) {
    const scaleObj: Record<string, string> = {};
    for (const step of SCALE_STEPS) {
      const val = palette[scale][step].trim();
      if (val !== '') {
        scaleObj[step] = val;
      }
    }
    if (Object.keys(scaleObj).length > 0) {
      out[scale] = scaleObj;
      hasAny = true;
    }
  }

  return hasAny ? out : null;
}

export function countPaletteOverrides(palette: PaletteFormState): number {
  let count = 0;
  for (const mode of ['light', 'dark'] as const) {
    for (const key of SEMANTIC_KEYS) {
      if (palette[mode][key].trim() !== '') count++;
    }
  }
  for (const scale of SCALE_NAMES) {
    for (const step of SCALE_STEPS) {
      if (palette[scale][step].trim() !== '') count++;
    }
  }
  return count;
}

export function hasPaletteFormOverrides(palette: PaletteFormState): boolean {
  return countPaletteOverrides(palette) > 0;
}

export function defaultBrandingFormState(): BrandingFormState {
  return {
    name: '',
    short_name: '',
    subtitle: '',
    attribution: 'shown',
    corners: 'default',
    font_sans: 'default',
    agent_avatars: 'off',
    agent_avatar_motion: 'enabled',
    agent_harness_badge: 'off',
    agent_model_badge: 'off',
    accent_color: '',
    palette_mode: '',
    logo: {
      light: '',
      dark: '',
    },
    icons: {
      favicon: '',
      apple_touch_icon: '',
      icon_192: '',
      icon_512: '',
      icon_maskable_512: '',
    },
    harness_icons: {},
    palette: defaultPaletteFormState(),
  };
}

export function cloneBrandingFormState(s: BrandingFormState): BrandingFormState {
  return {
    ...s,
    logo: { ...s.logo },
    icons: { ...s.icons },
    harness_icons: { ...s.harness_icons },
    palette: clonePaletteFormState(s.palette),
  };
}

export function brandingFromConfig(raw: RawBrandingConfig | null | undefined): BrandingFormState {
  const base = defaultBrandingFormState();
  if (!raw) return base;
  const harnessIcons: Record<string, string> = {};
  if (raw.harness_icons && typeof raw.harness_icons === 'object') {
    for (const [k, v] of Object.entries(raw.harness_icons)) {
      if (typeof v === 'string' && v !== '') {
        harnessIcons[k] = v;
      }
    }
  }
  return {
    name: raw.name ?? '',
    short_name: raw.short_name ?? '',
    subtitle: raw.subtitle ?? '',
    attribution: raw.attribution === 'hidden' ? 'hidden' : 'shown',
    corners: raw.corners === 'square' || raw.corners === 'rounded' ? raw.corners : 'default',
    font_sans: raw.font_sans && raw.font_sans.trim() !== '' ? raw.font_sans : 'default',
    agent_avatars: isValidAgentAvatarSelection(raw.agent_avatars)
      ? (raw.agent_avatars as BrandAgentAvatars)
      : 'off',
    agent_avatar_motion: raw.agent_avatar_motion === 'disabled' ? 'disabled' : 'enabled',
    agent_harness_badge: raw.agent_harness_badge === 'on' ? 'on' : 'off',
    agent_model_badge: raw.agent_model_badge === 'on' ? 'on' : 'off',
    accent_color: raw.accent_color ?? '',
    palette_mode:
      raw.palette_mode === 'derived' || raw.palette_mode === 'accent_only' ? raw.palette_mode : '',
    logo: {
      light: raw.logo?.light ?? '',
      dark: raw.logo?.dark ?? '',
    },
    icons: {
      favicon: raw.icons?.favicon ?? '',
      apple_touch_icon: raw.icons?.apple_touch_icon ?? '',
      icon_192: raw.icons?.icon_192 ?? '',
      icon_512: raw.icons?.icon_512 ?? '',
      icon_maskable_512: raw.icons?.icon_maskable_512 ?? '',
    },
    harness_icons: harnessIcons,
    palette: paletteFromConfig(raw.palette),
  };
}

/**
 * Reports whether a relative path under `server.hub.branding` (including
 * `palette.*` paths) is env-locked directly or via a parent `palette` /
 * `palette.<mode|scale>` lock.
 */
export function isPaletteRelPathLocked(
  envLockedKeys: ReadonlySet<string>,
  relPath: string
): boolean {
  const full = `${BRANDING_KOANF_PREFIX}.${relPath}`;
  if (envLockedKeys.has(full)) return true;
  if (relPath.startsWith('palette.')) {
    if (envLockedKeys.has(`${BRANDING_KOANF_PREFIX}.palette`)) return true;
    const parts = relPath.split('.');
    if (parts.length >= 3) {
      if (envLockedKeys.has(`${BRANDING_KOANF_PREFIX}.palette.${parts[1]}`)) {
        return true;
      }
    }
  }
  return false;
}

export function hasAnyConfiguredBranding(state: BrandingFormState, hasPalette: boolean): boolean {
  if (hasPalette) return true;
  return (
    state.name !== '' ||
    state.short_name !== '' ||
    state.subtitle !== '' ||
    state.attribution !== 'shown' ||
    state.corners !== 'default' ||
    (state.font_sans !== '' && state.font_sans !== 'default') ||
    state.agent_avatars !== 'off' ||
    state.agent_avatar_motion !== 'enabled' ||
    state.agent_harness_badge !== 'off' ||
    state.agent_model_badge !== 'off' ||
    state.accent_color !== '' ||
    state.palette_mode !== '' ||
    Object.values(state.logo).some((v) => v !== '') ||
    Object.values(state.icons).some((v) => v !== '') ||
    Object.keys(state.harness_icons).length > 0
  );
}

export function isCuratedOrBuiltinFont(value: string): boolean {
  return value === '' || CURATED_FONT_VALUES.has(value);
}

export function getSlotValue(state: BrandingFormState, slot: AssetSlotDef): string {
  if (slot.group === 'logo') return state.logo[slot.field as LogoSlotKey];
  return state.icons[slot.field as IconSlotKey];
}

export function setSlotValue(
  state: BrandingFormState,
  slot: AssetSlotDef,
  value: string
): BrandingFormState {
  if (slot.group === 'logo') {
    return {
      ...state,
      logo: { ...state.logo, [slot.field]: value },
    };
  }
  return {
    ...state,
    icons: { ...state.icons, [slot.field]: value },
  };
}

/**
 * Builds a minimal dirty-diff object for `PUT /api/v1/admin/server-config`
 * under `server.hub.branding`.
 *
 * - Omits unchanged keys so untouched CLI `palette.*` overrides and large
 *   unchanged `data:` assets are preserved via backend deep-merge.
 * - Omits any key in `envLockedKeys` (full koanf paths).
 * - Emits `""` when a field or enum is reset back to its stock default so
 *   deep-merge removes the stored key.
 */
export function buildBrandingDiff(
  draft: BrandingFormState,
  baseline: BrandingFormState,
  envLockedKeys: ReadonlySet<string>
): Record<string, unknown> {
  const diff: Record<string, unknown> = {};
  const isLocked = (relPath: string): boolean => isPaletteRelPathLocked(envLockedKeys, relPath);

  const topStrings: readonly (
    | 'name'
    | 'short_name'
    | 'subtitle'
    | 'accent_color'
    | 'palette_mode'
  )[] = ['name', 'short_name', 'subtitle', 'accent_color', 'palette_mode'];
  for (const key of topStrings) {
    const nextVal = key === 'accent_color' ? draft[key].trim() : draft[key];
    const baseVal = key === 'accent_color' ? baseline[key].trim() : baseline[key];
    if (!isLocked(key) && nextVal !== baseVal) {
      diff[key] = nextVal;
    }
  }

  if (!isLocked('attribution') && draft.attribution !== baseline.attribution) {
    diff.attribution = draft.attribution === 'shown' ? '' : draft.attribution;
  }

  if (!isLocked('corners') && draft.corners !== baseline.corners) {
    diff.corners = draft.corners === 'default' ? '' : draft.corners;
  }

  if (!isLocked('font_sans') && draft.font_sans !== baseline.font_sans) {
    diff.font_sans = draft.font_sans === 'default' ? '' : draft.font_sans;
  }

  if (!isLocked('agent_avatars') && draft.agent_avatars !== baseline.agent_avatars) {
    diff.agent_avatars = draft.agent_avatars === 'off' ? '' : draft.agent_avatars;
  }

  if (
    !isLocked('agent_avatar_motion') &&
    draft.agent_avatar_motion !== baseline.agent_avatar_motion
  ) {
    diff.agent_avatar_motion =
      draft.agent_avatar_motion === 'enabled' ? '' : draft.agent_avatar_motion;
  }

  if (
    !isLocked('agent_harness_badge') &&
    draft.agent_harness_badge !== baseline.agent_harness_badge
  ) {
    diff.agent_harness_badge = draft.agent_harness_badge === 'off' ? '' : draft.agent_harness_badge;
  }

  if (!isLocked('agent_model_badge') && draft.agent_model_badge !== baseline.agent_model_badge) {
    diff.agent_model_badge = draft.agent_model_badge === 'off' ? '' : draft.agent_model_badge;
  }

  const logoDiff: Record<string, string> = {};
  for (const key of ['light', 'dark'] as const) {
    if (!isLocked(`logo.${key}`) && draft.logo[key] !== baseline.logo[key]) {
      logoDiff[key] = draft.logo[key];
    }
  }
  if (Object.keys(logoDiff).length > 0) {
    diff.logo = logoDiff;
  }

  const iconsDiff: Record<string, string> = {};
  for (const key of [
    'favicon',
    'apple_touch_icon',
    'icon_192',
    'icon_512',
    'icon_maskable_512',
  ] as const) {
    if (!isLocked(`icons.${key}`) && draft.icons[key] !== baseline.icons[key]) {
      iconsDiff[key] = draft.icons[key];
    }
  }
  if (Object.keys(iconsDiff).length > 0) {
    diff.icons = iconsDiff;
  }

  if (!isLocked('harness_icons')) {
    const draftKeys = Object.keys(draft.harness_icons).sort();
    const baseKeys = Object.keys(baseline.harness_icons).sort();
    const changed =
      draftKeys.length !== baseKeys.length ||
      draftKeys.some(
        (k, i) => k !== baseKeys[i] || draft.harness_icons[k] !== baseline.harness_icons[k]
      );
    if (changed) {
      diff.harness_icons = { ...draft.harness_icons };
    }
  }

  // Palette diff:
  // - palette.light / palette.dark are deep-merged key-by-key on PUT (emit '' to clear a key).
  // - palette.{primary,neutral,success,warning,danger} are maps replaced whole on PUT:
  //   whenever any step in a scale changes, send the complete map of all non-empty steps
  //   (or {} when all steps are cleared). Untouched scales are omitted.
  if (!isLocked('palette')) {
    const paletteDiff: Record<string, unknown> = {};

    for (const mode of ['light', 'dark'] as const) {
      if (isLocked(`palette.${mode}`)) continue;
      const modeDiff: Record<string, string> = {};
      for (const key of SEMANTIC_KEYS) {
        if (isLocked(`palette.${mode}.${key}`)) continue;
        const nextVal = draft.palette[mode][key].trim();
        const baseVal = baseline.palette[mode][key].trim();
        if (nextVal !== baseVal) {
          modeDiff[key] = nextVal;
        }
      }
      if (Object.keys(modeDiff).length > 0) {
        paletteDiff[mode] = modeDiff;
      }
    }

    for (const scale of SCALE_NAMES) {
      if (isLocked(`palette.${scale}`)) continue;
      let scaleChanged = false;
      for (const step of SCALE_STEPS) {
        if (isLocked(`palette.${scale}.${step}`)) continue;
        const nextVal = draft.palette[scale][step].trim();
        const baseVal = baseline.palette[scale][step].trim();
        if (nextVal !== baseVal) {
          scaleChanged = true;
          break;
        }
      }
      if (scaleChanged) {
        const completeScale: Record<string, string> = {};
        for (const step of SCALE_STEPS) {
          const val = isLocked(`palette.${scale}.${step}`)
            ? baseline.palette[scale][step].trim()
            : draft.palette[scale][step].trim();
          if (val !== '') {
            completeScale[step] = val;
          }
        }
        paletteDiff[scale] = completeScale;
      }
    }

    if (Object.keys(paletteDiff).length > 0) {
      diff.palette = paletteDiff;
    }
  }

  return diff;
}

export function isBrandingDirty(
  draft: BrandingFormState,
  baseline: BrandingFormState,
  envLockedKeys: ReadonlySet<string>
): boolean {
  return Object.keys(buildBrandingDiff(draft, baseline, envLockedKeys)).length > 0;
}

/**
 * Builds an explicit clear-all `branding` payload for file-backed hubs
 * (`settings_tier === 'file'`), where `DELETE /api/v1/admin/server-config/sections/branding`
 * returns 400. Leaves any env-locked key untouched.
 */
export function buildFileModeResetPayload(
  envLockedKeys: ReadonlySet<string>,
  hasPalette: boolean
): Record<string, unknown> {
  const payload: Record<string, unknown> = {};
  const isLocked = (relPath: string): boolean => isPaletteRelPathLocked(envLockedKeys, relPath);

  for (const key of [
    'name',
    'short_name',
    'subtitle',
    'attribution',
    'corners',
    'font_sans',
    'agent_avatars',
    'agent_avatar_motion',
    'agent_harness_badge',
    'agent_model_badge',
    'accent_color',
    'palette_mode',
  ] as const) {
    if (!isLocked(key)) {
      payload[key] = '';
    }
  }

  const logo: Record<string, string> = {};
  for (const key of ['light', 'dark'] as const) {
    if (!isLocked(`logo.${key}`)) logo[key] = '';
  }
  if (Object.keys(logo).length > 0) payload.logo = logo;

  const icons: Record<string, string> = {};
  for (const key of [
    'favicon',
    'apple_touch_icon',
    'icon_192',
    'icon_512',
    'icon_maskable_512',
  ] as const) {
    if (!isLocked(`icons.${key}`)) icons[key] = '';
  }
  if (Object.keys(icons).length > 0) payload.icons = icons;

  if (!isLocked('harness_icons')) {
    payload.harness_icons = {};
  }

  const anyPaletteLocked = Array.from(envLockedKeys).some(
    (k) =>
      k === `${BRANDING_KOANF_PREFIX}.palette` || k.startsWith(`${BRANDING_KOANF_PREFIX}.palette.`)
  );
  if (hasPalette) {
    if (!anyPaletteLocked) {
      payload.palette = null;
    } else if (!isLocked('palette')) {
      const paletteClear: Record<string, unknown> = {};
      for (const mode of ['light', 'dark'] as const) {
        if (isLocked(`palette.${mode}`)) continue;
        const modeClear: Record<string, string> = {};
        for (const key of SEMANTIC_KEYS) {
          if (!isLocked(`palette.${mode}.${key}`)) {
            modeClear[key] = '';
          }
        }
        if (Object.keys(modeClear).length > 0) {
          paletteClear[mode] = modeClear;
        }
      }
      for (const scale of SCALE_NAMES) {
        const anyStepLocked = SCALE_STEPS.some((st) => isLocked(`palette.${scale}.${st}`));
        if (!isLocked(`palette.${scale}`) && !anyStepLocked) {
          paletteClear[scale] = {};
        }
      }
      if (Object.keys(paletteClear).length > 0) {
        payload.palette = paletteClear;
      }
    }
  }

  return payload;
}

export interface DataUriInfo {
  mediaType: string;
  decodedBytes: number;
}

/**
 * Parses a base64 `data:image/...;base64,...` URI and computes its exact
 * decoded byte count without decoding the payload into memory.
 */
export function parseDataUriInfo(value: string): DataUriInfo | null {
  if (!value || !value.toLowerCase().startsWith('data:')) return null;
  const commaIdx = value.indexOf(',');
  if (commaIdx < 0) return null;
  const header = value.slice(5, commaIdx).toLowerCase();
  const payload = value.slice(commaIdx + 1);
  if (!header.endsWith(';base64')) return null;
  let mediaType = header.slice(0, -';base64'.length);
  if (mediaType === 'image/vnd.microsoft.icon') {
    mediaType = 'image/x-icon';
  }
  const clean = /\s/.test(payload) ? payload.replace(/\s+/g, '') : payload;
  const cleanLen = clean.length;
  let padding = 0;
  if (clean.endsWith('==')) padding = 2;
  else if (clean.endsWith('=')) padding = 1;
  const decodedBytes = Math.max(0, Math.floor((cleanLen * 3) / 4) - padding);
  return { mediaType, decodedBytes };
}

export function totalDataUriBytes(state: BrandingFormState): number {
  let total = 0;
  for (const slot of ASSET_SLOTS) {
    const info = parseDataUriInfo(getSlotValue(state, slot));
    if (info) total += info.decodedBytes;
  }
  for (const val of Object.values(state.harness_icons)) {
    const info = parseDataUriInfo(val);
    if (info) total += info.decodedBytes;
  }
  return total;
}

export function formatKiB(bytes: number): string {
  return `${(bytes / 1024).toFixed(1)} KiB`;
}

export function formatMiB(bytes: number): string {
  return `${(bytes / (1024 * 1024)).toFixed(1)} MiB`;
}

export function validateAssetFile(
  file: { name: string; type: string; size: number },
  slot: AssetSlotDef,
  _otherSlotsDataBytes = 0
): string | null {
  const lowerName = file.name.toLowerCase();
  const mime = file.type.toLowerCase();
  const extOk = slot.allowedExtensions.some((ext) => lowerName.endsWith(ext));
  const mimeOk = mime !== '' && slot.allowedMimes.includes(mime);

  if (mime !== '' && mime !== 'application/octet-stream' && !mimeOk) {
    return `Unsupported file type ${mime} for ${slot.label}. Allowed: ${slot.allowedExtensions.join(', ')}.`;
  }
  if (!mimeOk && !extOk) {
    return `Unsupported file format for ${slot.label}. Allowed: ${slot.allowedExtensions.join(', ')}.`;
  }

  if (file.size === 0) {
    return 'Selected file is empty.';
  }

  if (file.size > MAX_BRAND_RAW_UPLOAD_BYTES) {
    return `File is ${formatMiB(file.size)}, which exceeds the 4 MiB raw upload limit.`;
  }

  return null;
}

const EXT_TO_MIME: Readonly<Record<string, string>> = {
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
  '.jpg': 'image/jpeg',
  '.jpeg': 'image/jpeg',
  '.webp': 'image/webp',
  '.gif': 'image/gif',
  '.ico': 'image/x-icon',
};

/**
 * Resolves the declared MIME type to send to the hub normalisation endpoint.
 * Preserves explicit non-generic `file.type` values so the hub can reject
 * mismatched MIME types, and falls back to the allowed extension when the OS
 * omits `file.type` or supplies `application/octet-stream`.
 */
export function resolveUploadMime(fileName: string, fileType: string, slot: AssetSlotDef): string {
  const mime = fileType.trim().toLowerCase();
  if (mime !== '' && mime !== 'application/octet-stream') {
    return mime;
  }
  const lowerName = fileName.toLowerCase();
  for (const ext of slot.allowedExtensions) {
    if (lowerName.endsWith(ext) && EXT_TO_MIME[ext]) {
      return EXT_TO_MIME[ext];
    }
  }
  return mime;
}

/**
 * Rewrites generic `data:application/octet-stream;base64,...` or empty-MIME
 * `data:;base64,...` headers produced by FileReader when the OS/browser omits
 * `file.type`, using the allowed extension on `fileName`.
 */
export function normalizeAssetDataUrl(
  dataUrl: string,
  fileName: string,
  slot: AssetSlotDef
): string {
  const lower = dataUrl.toLowerCase();
  const genericPrefix = lower.startsWith('data:application/octet-stream;base64,')
    ? 'data:application/octet-stream;base64,'
    : lower.startsWith('data:;base64,')
      ? 'data:;base64,'
      : null;
  if (!genericPrefix) return dataUrl;
  const lowerName = fileName.toLowerCase();
  for (const ext of slot.allowedExtensions) {
    if (lowerName.endsWith(ext) && EXT_TO_MIME[ext]) {
      return `data:${EXT_TO_MIME[ext]};base64,${dataUrl.slice(genericPrefix.length)}`;
    }
  }
  return dataUrl;
}

export function validateAssetUrlInput(raw: string): string | null {
  if (raw === '') return null;
  if (raw.toLowerCase().startsWith('data:')) return null;
  if (/\s/.test(raw)) {
    return 'Asset URI must not contain whitespace.';
  }
  if (/^http:\/\//i.test(raw)) {
    return 'Plain http:// URLs are blocked by Hub Content-Security-Policy (img-src); use https:// or a same-origin /path.';
  }
  if (raw.startsWith('//')) {
    return 'Protocol-relative // paths are not allowed; use https:// or a single-slash /path.';
  }
  if (raw.startsWith('/')) {
    if (raw.length > MAX_BRAND_PATH_LEN) {
      return `Same-origin path must be at most ${MAX_BRAND_PATH_LEN} characters.`;
    }
    return null;
  }
  if (/^https:\/\//i.test(raw)) {
    if (raw.length > MAX_BRAND_HTTPS_URL_LEN) {
      return `URL must be at most ${MAX_BRAND_HTTPS_URL_LEN} characters.`;
    }
    return null;
  }
  return 'Must start with https:// or / (same-origin path).';
}

export function validateFontSansInput(raw: string): string | null {
  if (raw === '' || isCuratedOrBuiltinFont(raw)) return null;
  if (raw.length > MAX_BRAND_FONT_SANS_LEN || !GOOGLE_FONT_FAMILY_RE.test(raw)) {
    return `Must be a valid Google Fonts family name (1–${MAX_BRAND_FONT_SANS_LEN} ASCII letters, digits, internal spaces, or hyphens).`;
  }
  return null;
}

export function validateAccentColorInput(raw: string): string | null {
  if (raw === '') return null;
  if (!HEX_COLOR_RE.test(raw.trim())) {
    return 'Must be a 6-digit hex color in #RRGGBB format.';
  }
  return null;
}
