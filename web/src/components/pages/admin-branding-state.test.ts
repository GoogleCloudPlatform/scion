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

import { describe, it, expect } from 'vitest';
import {
  ASSET_SLOTS,
  BRANDING_KOANF_PREFIX,
  BRANDING_PRESETS,
  MAX_BRAND_ASSET_BYTES,
  MAX_BRAND_RAW_UPLOAD_BYTES,
  MAX_BRAND_TOTAL_BYTES,
  brandingFromConfig,
  buildBrandingDiff,
  buildFileModeResetPayload,
  cloneBrandingFormState,
  countPaletteOverrides,
  defaultBrandingFormState,
  defaultPaletteFormState,
  formatKiB,
  hasAnyConfiguredBranding,
  hasPaletteFormOverrides,
  isBrandingDirty,
  isCuratedOrBuiltinFont,
  isPaletteRelPathLocked,
  matchBrandingPreset,
  normalizeAssetDataUrl,
  paletteFormToRawConfig,
  parseDataUriInfo,
  resolveUploadMime,
  totalDataUriBytes,
  validateAccentColorInput,
  validateAssetFile,
  validateAssetUrlInput,
  validateFontSansInput,
  type BrandingFormState,
} from './admin-branding-state.js';

function makeDataUri(mediaType: string, byteLength: number): string {
  const bytes = new Uint8Array(byteLength);
  let binary = '';
  for (let i = 0; i < bytes.length; i++) binary += String.fromCharCode(bytes[i]);
  return `data:${mediaType};base64,${btoa(binary)}`;
}

describe('admin-branding-state', () => {
  describe('brandingFromConfig', () => {
    it('normalizes empty/undefined config to stock defaults', () => {
      const state = brandingFromConfig(undefined);
      expect(state).toEqual({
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
        logo: { light: '', dark: '' },
        icons: {
          favicon: '',
          apple_touch_icon: '',
          icon_192: '',
          icon_512: '',
          icon_maskable_512: '',
        },
        harness_icons: {},
        palette: defaultPaletteFormState(),
      });
    });

    it('preserves configured values from raw server config', () => {
      const state = brandingFromConfig({
        name: 'Acme Cloud',
        short_name: 'Acme',
        subtitle: 'Engineering Platform',
        attribution: 'hidden',
        corners: 'square',
        font_sans: 'ibm-plex-sans',
        accent_color: '#0d9488',
        palette_mode: 'derived',
        logo: { light: 'https://cdn.example.com/light.svg' },
        icons: { favicon: '/favicon-custom.svg', icon_192: 'https://cdn.example.com/192.png' },
      });
      expect(state.name).toBe('Acme Cloud');
      expect(state.short_name).toBe('Acme');
      expect(state.subtitle).toBe('Engineering Platform');
      expect(state.attribution).toBe('hidden');
      expect(state.corners).toBe('square');
      expect(state.font_sans).toBe('ibm-plex-sans');
      expect(state.accent_color).toBe('#0d9488');
      expect(state.palette_mode).toBe('derived');
      expect(state.logo).toEqual({ light: 'https://cdn.example.com/light.svg', dark: '' });
      expect(state.icons.favicon).toBe('/favicon-custom.svg');
      expect(state.icons.icon_192).toBe('https://cdn.example.com/192.png');
      expect(state.icons.icon_512).toBe('');
    });
  });

  describe('hasPaletteFormOverrides & isPaletteRelPathLocked', () => {
    it('reports whether any palette form override is set', () => {
      const empty = defaultPaletteFormState();
      expect(hasPaletteFormOverrides(empty)).toBe(false);
      const withSemantic = { ...empty, light: { ...empty.light, primary: '#1d4ed8' } };
      expect(hasPaletteFormOverrides(withSemantic)).toBe(true);
      const withScale = { ...empty, neutral: { ...empty.neutral, '50': '#fafaf9' } };
      expect(hasPaletteFormOverrides(withScale)).toBe(true);
    });

    it('matches direct, mode/scale parent, and root palette locks', () => {
      const root = new Set([`${BRANDING_KOANF_PREFIX}.palette`]);
      expect(isPaletteRelPathLocked(root, 'palette.light.primary')).toBe(true);
      expect(isPaletteRelPathLocked(root, 'palette.primary.600')).toBe(true);
      expect(isPaletteRelPathLocked(root, 'name')).toBe(false);

      const mode = new Set([`${BRANDING_KOANF_PREFIX}.palette.light`]);
      expect(isPaletteRelPathLocked(mode, 'palette.light.primary')).toBe(true);
      expect(isPaletteRelPathLocked(mode, 'palette.dark.primary')).toBe(false);

      const scale = new Set([`${BRANDING_KOANF_PREFIX}.palette.primary`]);
      expect(isPaletteRelPathLocked(scale, 'palette.primary.600')).toBe(true);
      expect(isPaletteRelPathLocked(scale, 'palette.neutral.600')).toBe(false);
    });
  });

  describe('buildBrandingDiff', () => {
    it('returns empty object when nothing changed', () => {
      const base = brandingFromConfig({ name: 'Acme', accent_color: '#0d9488' });
      expect(buildBrandingDiff(base, base, new Set())).toEqual({});
      expect(isBrandingDirty(base, base, new Set())).toBe(false);
    });

    it('sends only changed keys, omitting untouched fields and never including palette', () => {
      const base = brandingFromConfig({
        name: 'Acme',
        subtitle: 'Old',
        logo: {
          light: makeDataUri('image/png', 64),
          dark: 'https://cdn.example.com/dark.svg',
        },
        palette: { light: { primary: '#1d4ed8' } },
      });
      const draft: BrandingFormState = {
        ...base,
        logo: { ...base.logo },
        icons: { ...base.icons },
        name: 'Acme Platform',
      };
      const diff = buildBrandingDiff(draft, base, new Set());
      expect(diff).toEqual({ name: 'Acme Platform' });
      expect('palette' in diff).toBe(false);
      expect('logo' in diff).toBe(false);
    });

    it('emits empty string when resetting a string or enum field back to default', () => {
      const base = brandingFromConfig({
        name: 'Acme',
        attribution: 'hidden',
        corners: 'square',
        font_sans: 'dm-sans',
        accent_color: '#0d9488',
        logo: { light: 'https://cdn.example.com/light.svg' },
      });
      const draft: BrandingFormState = {
        ...base,
        name: '',
        attribution: 'shown',
        corners: 'default',
        font_sans: 'default',
        agent_avatars: 'off',
        agent_avatar_motion: 'enabled',
        agent_harness_badge: 'off',
        agent_model_badge: 'off',
        accent_color: '',
        palette_mode: '',
        logo: { light: '', dark: '' },
        icons: { ...base.icons },
      };
      const diff = buildBrandingDiff(draft, base, new Set());
      expect(diff).toEqual({
        name: '',
        attribution: '',
        corners: '',
        font_sans: '',
        accent_color: '',
        logo: { light: '' },
      });
    });

    it('omits env-locked keys even if draft differs from baseline', () => {
      const base = brandingFromConfig({ name: 'Old' });
      const draft: BrandingFormState = {
        ...base,
        name: 'New',
        subtitle: 'Updated',
        logo: { light: 'https://cdn.example.com/a.svg', dark: '' },
        icons: { ...base.icons },
      };
      const locked = new Set([
        `${BRANDING_KOANF_PREFIX}.name`,
        `${BRANDING_KOANF_PREFIX}.logo.light`,
      ]);
      const diff = buildBrandingDiff(draft, base, locked);
      expect(diff).toEqual({ subtitle: 'Updated' });
    });

    it('trims accent_color before diffing and sending', () => {
      const base = brandingFromConfig({});
      const draft: BrandingFormState = {
        ...base,
        accent_color: '  #0d9488  ',
        logo: { ...base.logo },
        icons: { ...base.icons },
      };
      expect(buildBrandingDiff(draft, base, new Set())).toEqual({ accent_color: '#0d9488' });
    });

    it('diffs semantic palette tokens key-by-key and emits empty string on reset', () => {
      const base = brandingFromConfig({
        palette: {
          light: { primary: '#0f766e', bg: '#fafaf9' },
          dark: { primary: '#2dd4bf' },
        },
      });
      const draft = cloneBrandingFormState(base);
      draft.palette.light.primary = '#115e59';
      draft.palette.light.bg = '';

      const diff = buildBrandingDiff(draft, base, new Set());
      expect(diff).toEqual({
        palette: {
          light: { primary: '#115e59', bg: '' },
        },
      });
      expect(countPaletteOverrides(draft.palette)).toBe(2);
      expect(paletteFormToRawConfig(draft.palette)).toEqual({
        light: { primary: '#115e59' },
        dark: { primary: '#2dd4bf' },
      });
    });

    it('sends complete scale maps on PUT (omitting cleared steps) and {} when a ramp is cleared', () => {
      const base = brandingFromConfig({
        palette: {
          primary: { '500': '#008e82', '600': '#007268' },
          neutral: { '50': '#fafaf9' },
        },
      });
      const draft = cloneBrandingFormState(base);
      // Modify 600, clear 500, add 700; leave neutral untouched
      draft.palette.primary['500'] = '';
      draft.palette.primary['600'] = '#0f766e';
      draft.palette.primary['700'] = '#115e59';

      const diff = buildBrandingDiff(draft, base, new Set());
      expect(diff).toEqual({
        palette: {
          primary: { '600': '#0f766e', '700': '#115e59' },
        },
      });

      // Clearing all steps of neutral emits {}
      const draftClear = cloneBrandingFormState(base);
      draftClear.palette.neutral['50'] = '';
      expect(buildBrandingDiff(draftClear, base, new Set())).toEqual({
        palette: { neutral: {} },
      });
    });

    it('omits env-locked palette keys from dirty diff and preserves them in file-mode reset', () => {
      const base = brandingFromConfig({
        palette: {
          light: { primary: '#0f766e', bg: '#fafaf9' },
        },
      });
      const draft = cloneBrandingFormState(base);
      draft.palette.light.primary = '#115e59';
      draft.palette.light.bg = '#ffffff';

      const locked = new Set([`${BRANDING_KOANF_PREFIX}.palette.light.primary`]);
      expect(buildBrandingDiff(draft, base, locked)).toEqual({
        palette: { light: { bg: '#ffffff' } },
      });

      const resetPayload = buildFileModeResetPayload(locked, true);
      expect(resetPayload.palette).toBeTruthy();
      const p = resetPayload.palette as {
        light: Record<string, string>;
        dark: Record<string, string>;
        primary: Record<string, string>;
      };
      expect('primary' in p.light).toBe(false);
      expect(p.light.bg).toBe('');
      expect(p.dark.primary).toBe('');
      expect(p.primary).toEqual({});

      // Whole-mode lock (palette.light) omits light while still clearing dark and scales
      const modeLocked = new Set([`${BRANDING_KOANF_PREFIX}.palette.light`]);
      const modeReset = buildFileModeResetPayload(modeLocked, true).palette as Record<
        string,
        unknown
      >;
      expect('light' in modeReset).toBe(false);
      expect('dark' in modeReset).toBe(true);
      expect(modeReset.primary).toEqual({});

      // Scale-level and step-level locks preserve those scales while clearing unlocked scales
      const scaleLocked = new Set([
        `${BRANDING_KOANF_PREFIX}.palette.primary`,
        `${BRANDING_KOANF_PREFIX}.palette.neutral.50`,
      ]);
      const scaleReset = buildFileModeResetPayload(scaleLocked, true).palette as Record<
        string,
        unknown
      >;
      expect('primary' in scaleReset).toBe(false);
      expect('neutral' in scaleReset).toBe(false);
      expect(scaleReset.success).toEqual({});
    });
  });

  describe('buildFileModeResetPayload', () => {
    it('clears all non-env-locked branding keys and includes palette: null when palette is set', () => {
      const locked = new Set([`${BRANDING_KOANF_PREFIX}.name`]);
      const payload = buildFileModeResetPayload(locked, true);
      expect('name' in payload).toBe(false);
      expect(payload.short_name).toBe('');
      expect(payload.subtitle).toBe('');
      expect(payload.attribution).toBe('');
      expect(payload.corners).toBe('');
      expect(payload.font_sans).toBe('');
      expect(payload.accent_color).toBe('');
      expect(payload.palette_mode).toBe('');
      expect(payload.logo).toEqual({ light: '', dark: '' });
      expect(payload.icons).toEqual({
        favicon: '',
        apple_touch_icon: '',
        icon_192: '',
        icon_512: '',
        icon_maskable_512: '',
      });
      expect(payload.palette).toBeNull();
    });

    it('omits palette when no palette overrides exist', () => {
      const payload = buildFileModeResetPayload(new Set(), false);
      expect('palette' in payload).toBe(false);
      expect(payload.palette_mode).toBe('');
    });

    it('omits palette_mode when env-locked', () => {
      const locked = new Set([`${BRANDING_KOANF_PREFIX}.palette_mode`]);
      const payload = buildFileModeResetPayload(locked, false);
      expect('palette_mode' in payload).toBe(false);
    });
  });

  describe('palette_mode diffing, env-lock, and preset matching', () => {
    it('never emits or flips palette_mode on unrelated edits (name/logo)', () => {
      const base = brandingFromConfig({
        name: 'Legacy Hub',
        accent_color: '#0d9488',
      });
      expect(base.palette_mode).toBe('');
      const draft = cloneBrandingFormState(base);
      draft.name = 'Renamed Hub';
      draft.logo.light = 'https://cdn.example.com/logo.svg';

      const diff = buildBrandingDiff(draft, base, new Set());
      expect(diff).toEqual({
        name: 'Renamed Hub',
        logo: { light: 'https://cdn.example.com/logo.svg' },
      });
      expect('palette_mode' in diff).toBe(false);
    });

    it('emits palette_mode when adopted or cleared back to stock, and respects env-lock', () => {
      const legacyBase = brandingFromConfig({ accent_color: '#0d9488' });
      const adopted = cloneBrandingFormState(legacyBase);
      adopted.palette_mode = 'derived';
      expect(buildBrandingDiff(adopted, legacyBase, new Set())).toEqual({
        palette_mode: 'derived',
      });

      const locked = new Set([`${BRANDING_KOANF_PREFIX}.palette_mode`]);
      expect(isPaletteRelPathLocked(locked, 'palette_mode')).toBe(true);
      expect(buildBrandingDiff(adopted, legacyBase, locked)).toEqual({});

      const derivedBase = brandingFromConfig({ accent_color: '#0d9488', palette_mode: 'derived' });
      const cleared = cloneBrandingFormState(derivedBase);
      cleared.accent_color = '';
      cleared.palette_mode = '';
      expect(buildBrandingDiff(cleared, derivedBase, new Set())).toEqual({
        accent_color: '',
        palette_mode: '',
      });
    });

    it('treats palette_mode alone as configured branding in hasAnyConfiguredBranding', () => {
      const state = brandingFromConfig({ palette_mode: 'derived' });
      expect(hasAnyConfiguredBranding(state, false)).toBe(true);
    });

    it('matches all 9 curated presets deterministically and returns null on custom/overrides', () => {
      expect(BRANDING_PRESETS).toHaveLength(9);

      const stock = brandingFromConfig({});
      expect(matchBrandingPreset(stock)?.id).toBe('stock');

      const stockExplicitLegacy = brandingFromConfig({ palette_mode: 'accent_only' });
      expect(matchBrandingPreset(stockExplicitLegacy)?.id).toBe('stock');

      const teal = brandingFromConfig({ accent_color: '#0D9488', palette_mode: 'derived' });
      expect(matchBrandingPreset(teal)?.id).toBe('teal');

      const legacyTeal = brandingFromConfig({ accent_color: '#0d9488' });
      expect(matchBrandingPreset(legacyTeal)).toBeNull();

      const withOverride = cloneBrandingFormState(teal);
      withOverride.palette.light.bg = '#f4f7f6';
      expect(matchBrandingPreset(withOverride)).toBeNull();
    });
  });

  describe('data: URI byte accounting & file validation', () => {
    it('parses data: URI media type and exact decoded byte length', () => {
      const uri = makeDataUri('image/png', 1024);
      const info = parseDataUriInfo(uri);
      expect(info).toEqual({ mediaType: 'image/png', decodedBytes: 1024 });
      expect(parseDataUriInfo('https://cdn.example.com/logo.png')).toBeNull();

      // Handles whitespace in base64 payload including trailing newline
      const withWs = `data:image/png;base64,AAAA\nBB==\n`;
      expect(parseDataUriInfo(withWs)).toEqual({ mediaType: 'image/png', decodedBytes: 4 });
    });

    it('sums decoded data: bytes across logo and icon slots only', () => {
      const state = brandingFromConfig({
        logo: {
          light: makeDataUri('image/svg+xml', 500),
          dark: 'https://cdn.example.com/dark.svg',
        },
        icons: {
          favicon: makeDataUri('image/png', 1500),
          icon_192: '/custom-192.png',
        },
      });
      expect(totalDataUriBytes(state)).toBe(2000);
      expect(formatKiB(1536)).toBe('1.5 KiB');
    });

    it('enforces slot MIME allowlists and accepts raster formats for icon slots', () => {
      const appleSlot = ASSET_SLOTS.find((s) => s.key === 'icons.apple_touch_icon')!;
      expect(
        validateAssetFile({ name: 'icon.svg', type: 'image/svg+xml', size: 1024 }, appleSlot, 0)
      ).toMatch(/Unsupported file type/i);
      expect(
        validateAssetFile({ name: 'icon.jpg', type: 'image/jpeg', size: 1024 }, appleSlot, 0)
      ).toBeNull();
      expect(
        validateAssetFile({ name: 'icon.png', type: 'image/png', size: 1024 }, appleSlot, 0)
      ).toBeNull();

      const logoSlot = ASSET_SLOTS.find((s) => s.key === 'logo.light')!;
      expect(
        validateAssetFile({ name: 'foo.svg', type: 'text/html', size: 500 }, logoSlot, 0)
      ).toMatch(/Unsupported file type/i);
      expect(validateAssetFile({ name: 'foo.svg', type: '', size: 500 }, logoSlot, 0)).toBeNull();
    });

    it('resolves upload MIME preserving explicit types and falling back to extension', () => {
      const logoSlot = ASSET_SLOTS.find((s) => s.key === 'logo.light')!;
      expect(resolveUploadMime('brand.svg', '', logoSlot)).toBe('image/svg+xml');
      expect(resolveUploadMime('photo.jpg', 'application/octet-stream', logoSlot)).toBe(
        'image/jpeg'
      );
      expect(resolveUploadMime('fake.png', 'image/jpeg', logoSlot)).toBe('image/jpeg');
    });

    it('rewrites generic octet-stream data: URI header from allowed extension', () => {
      const logoSlot = ASSET_SLOTS.find((s) => s.key === 'logo.light')!;
      const rewritten = normalizeAssetDataUrl(
        'data:application/octet-stream;base64,AAAA',
        'brand.svg',
        logoSlot
      );
      expect(rewritten).toBe('data:image/svg+xml;base64,AAAA');
    });

    it('accepts uploads up to 4 MiB raw cap and rejects files over 4 MiB', () => {
      const logoSlot = ASSET_SLOTS.find((s) => s.key === 'logo.light')!;
      // Larger than 128 KiB stored cap is accepted by browser and left to hub normalisation.
      expect(
        validateAssetFile(
          { name: 'large.png', type: 'image/png', size: MAX_BRAND_ASSET_BYTES + 1024 * 1024 },
          logoSlot,
          MAX_BRAND_TOTAL_BYTES - 32 * 1024
        )
      ).toBeNull();
      expect(
        validateAssetFile(
          { name: 'huge.png', type: 'image/png', size: MAX_BRAND_RAW_UPLOAD_BYTES + 1 },
          logoSlot,
          0
        )
      ).toMatch(/4 MiB/);
      expect(
        validateAssetFile({ name: 'empty.png', type: 'image/png', size: 0 }, logoSlot, 0)
      ).toMatch(/empty/i);
    });
  });

  describe('URL, font, and accent color validators', () => {
    it('flags plain http:// URLs and protocol-relative paths', () => {
      expect(validateAssetUrlInput('')).toBeNull();
      expect(validateAssetUrlInput('https://cdn.example.com/logo.svg')).toBeNull();
      expect(validateAssetUrlInput('/assets/logo.png')).toBeNull();
      expect(validateAssetUrlInput('http://example.com/logo.png')).toMatch(/http:\/\//i);
      expect(validateAssetUrlInput('//cdn.example.com/logo.png')).toMatch(/\/\//);
      expect(validateAssetUrlInput('ftp://example.com/logo.png')).toMatch(/https:\/\//);
    });

    it('validates font_sans curated presets and Google Fonts family regex', () => {
      expect(isCuratedOrBuiltinFont('default')).toBe(true);
      expect(isCuratedOrBuiltinFont('system')).toBe(true);
      expect(isCuratedOrBuiltinFont('ibm-plex-sans')).toBe(true);
      expect(isCuratedOrBuiltinFont('Lato')).toBe(false);

      expect(validateFontSansInput('default')).toBeNull();
      expect(validateFontSansInput('Lato')).toBeNull();
      expect(validateFontSansInput('Open Sans')).toBeNull();
      expect(validateFontSansInput('Bad;Font')).toMatch(/Google Fonts/i);
    });

    it('validates #RRGGBB accent color', () => {
      expect(validateAccentColorInput('')).toBeNull();
      expect(validateAccentColorInput('#0d9488')).toBeNull();
      expect(validateAccentColorInput('#FFF')).toMatch(/#RRGGBB/);
      expect(validateAccentColorInput('teal')).toMatch(/#RRGGBB/);
    });

    it('defaults, diffs, and resets agent_avatars and agent_avatar_motion independently', () => {
      const def = defaultBrandingFormState();
      expect(def.agent_avatars).toBe('off');
      expect(def.agent_avatar_motion).toBe('enabled');
      expect(hasAnyConfiguredBranding(def, false)).toBe(false);

      const loaded = brandingFromConfig({
        agent_avatars: 'pocket-bots',
        agent_avatar_motion: 'disabled',
      });
      expect(loaded.agent_avatars).toBe('pocket-bots');
      expect(loaded.agent_avatar_motion).toBe('disabled');
      expect(hasAnyConfiguredBranding(loaded, false)).toBe(true);

      // Independent motion change while avatars stay off.
      const motionOnly = { ...def, agent_avatar_motion: 'disabled' as const };
      expect(hasAnyConfiguredBranding(motionOnly, false)).toBe(true);
      expect(buildBrandingDiff(motionOnly, def, new Set())).toEqual({
        agent_avatar_motion: 'disabled',
      });

      // Resetting back to defaults emits '' to clear stored overrides.
      expect(buildBrandingDiff(def, loaded, new Set())).toEqual({
        agent_avatars: '',
        agent_avatar_motion: '',
      });

      // File-mode reset payload includes both avatar keys unless env-locked.
      const resetAll = buildFileModeResetPayload(new Set(), false);
      expect(resetAll.agent_avatars).toBe('');
      expect(resetAll.agent_avatar_motion).toBe('');

      const resetLocked = buildFileModeResetPayload(
        new Set(['server.hub.branding.agent_avatars']),
        false
      );
      expect('agent_avatars' in resetLocked).toBe(false);
      expect(resetLocked.agent_avatar_motion).toBe('');
    });

    it('defaults, diffs, and resets agent_harness_badge and agent_model_badge independently', () => {
      const def = defaultBrandingFormState();
      expect(def.agent_harness_badge).toBe('off');
      expect(def.agent_model_badge).toBe('off');
      expect(hasAnyConfiguredBranding(def, false)).toBe(false);

      const loadedHarness = brandingFromConfig({ agent_harness_badge: 'on' });
      expect(loadedHarness.agent_harness_badge).toBe('on');
      expect(loadedHarness.agent_model_badge).toBe('off');
      expect(hasAnyConfiguredBranding(loadedHarness, false)).toBe(true);

      const loadedModel = brandingFromConfig({ agent_model_badge: 'on' });
      expect(loadedModel.agent_harness_badge).toBe('off');
      expect(loadedModel.agent_model_badge).toBe('on');
      expect(hasAnyConfiguredBranding(loadedModel, false)).toBe(true);

      const harnessOn = { ...def, agent_harness_badge: 'on' as const };
      expect(buildBrandingDiff(harnessOn, def, new Set())).toEqual({
        agent_harness_badge: 'on',
      });

      const modelOn = { ...def, agent_model_badge: 'on' as const };
      expect(buildBrandingDiff(modelOn, def, new Set())).toEqual({
        agent_model_badge: 'on',
      });

      // Resetting back to default emits '' to clear stored override.
      expect(buildBrandingDiff(def, loadedHarness, new Set())).toEqual({
        agent_harness_badge: '',
      });
      expect(buildBrandingDiff(def, loadedModel, new Set())).toEqual({
        agent_model_badge: '',
      });

      const resetAll = buildFileModeResetPayload(new Set(), false);
      expect(resetAll.agent_harness_badge).toBe('');
      expect(resetAll.agent_model_badge).toBe('');

      const resetLocked = buildFileModeResetPayload(
        new Set(['server.hub.branding.agent_harness_badge']),
        false
      );
      expect('agent_harness_badge' in resetLocked).toBe(false);
      expect(resetLocked.agent_model_badge).toBe('');
    });

    it('loads, diffs, deletes, resets, and accounts for harness_icons in totalDataUriBytes', () => {
      const def = defaultBrandingFormState();
      const svgUri =
        'data:image/svg+xml;base64,' + btoa('<svg xmlns="http://www.w3.org/2000/svg"/>');
      const loaded = brandingFromConfig({ harness_icons: { claude: svgUri } });
      expect(loaded.harness_icons).toEqual({ claude: svgUri });
      expect(hasAnyConfiguredBranding(loaded, false)).toBe(true);
      expect(totalDataUriBytes(loaded)).toBeGreaterThan(0);

      // Adding an icon emits the full map in the diff.
      expect(buildBrandingDiff(loaded, def, new Set())).toEqual({
        harness_icons: { claude: svgUri },
      });

      // Deleting the last icon emits {} to clear stored overrides.
      expect(buildBrandingDiff(def, loaded, new Set())).toEqual({
        harness_icons: {},
      });

      // Unchanged map is omitted from diff.
      expect(buildBrandingDiff(loaded, loaded, new Set())).toEqual({});

      // File-mode reset clears harness_icons unless locked.
      const resetAll = buildFileModeResetPayload(new Set(), false);
      expect(resetAll.harness_icons).toEqual({});
      const resetLocked = buildFileModeResetPayload(
        new Set(['server.hub.branding.harness_icons']),
        false
      );
      expect('harness_icons' in resetLocked).toBe(false);
    });
  });
});
