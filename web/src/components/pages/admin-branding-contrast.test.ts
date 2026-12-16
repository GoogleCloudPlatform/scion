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

import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, it, expect } from 'vitest';
import {
  NEUTRAL_SHADE_ANCHORS,
  OKLCH_SHADE_ANCHORS,
  SCALE_NAMES,
  SCALE_STEPS,
  compositeAlphaContrast,
  contrastRatio,
  defaultNeutralScale,
  defaultPrimaryScale,
  formatContrastRatio,
  generateDerivedOKLCHScales,
  generateOKLCHScale,
  isValidHexColor,
  relativeLuminance,
  resolveBrandingPalette,
  type BrandingPaletteInput,
  type BrandingScaleMap,
  type BrandingSemanticTokens,
  type ScaleName,
} from './admin-branding-contrast.js';

interface GoldenFixture {
  ramps: Record<string, BrandingScaleMap>;
  scenarios: Array<{
    name: string;
    input: BrandingPaletteInput;
    hasCustomPalette: boolean;
    light?: BrandingSemanticTokens;
    dark?: BrandingSemanticTokens;
    errors: string[];
  }>;
  derivedScenarios: Array<{
    name: string;
    input: BrandingPaletteInput;
    hasCustomPalette: boolean;
    light?: BrandingSemanticTokens;
    dark?: BrandingSemanticTokens;
    scales?: Record<ScaleName, BrandingScaleMap>;
    errors: string[];
  }>;
}

const golden = JSON.parse(
  readFileSync(
    resolve(__dirname, '../../../../pkg/config/testdata/branding-palette-golden.json'),
    'utf8'
  )
) as GoldenFixture;

describe('admin-branding-contrast', () => {
  describe('WCAG 2.1 luminance and contrast vectors', () => {
    it('computes exact known WCAG 2.1 contrast ratios', () => {
      expect(relativeLuminance('#000000')).toBeCloseTo(0, 6);
      expect(relativeLuminance('#ffffff')).toBeCloseTo(1, 6);
      expect(contrastRatio('#ffffff', '#000000')).toBeCloseTo(21, 5);
      expect(contrastRatio('#000000', '#ffffff')).toBeCloseTo(21, 5);
      expect(contrastRatio('#ffffff', '#ffffff')).toBeCloseTo(1, 5);

      // Stock Tailwind blue-500 (#3b82f6) vs white is 3.68:1 (fails AA normal text)
      expect(contrastRatio('#3b82f6', '#ffffff')!).toBeCloseTo(3.68, 2);
      // Tailwind blue-600 (#2563eb) vs white is 5.17:1 (passes AA normal text)
      expect(contrastRatio('#2563eb', '#ffffff')!).toBeCloseTo(5.17, 2);
      // Mid-gray #777777 vs white is 4.48:1 (just below 4.50:1)
      expect(contrastRatio('#777777', '#ffffff')!).toBeCloseTo(4.48, 2);
      // #767676 vs white is 4.54:1 (classic WCAG AA boundary pass)
      expect(contrastRatio('#767676', '#ffffff')!).toBeCloseTo(4.54, 2);

      expect(formatContrastRatio(5.172)).toBe('5.17:1');
      expect(contrastRatio('not-a-hex', '#ffffff')).toBeNull();
    });

    it('computes alpha-composited contrast for dark badges', () => {
      // 0% alpha over surface equals surface; 100% alpha equals tint
      expect(compositeAlphaContrast('#f1f5f9', '#3b82f6', 0, '#1e293b')!).toBeCloseTo(
        contrastRatio('#f1f5f9', '#1e293b')!,
        5
      );
      expect(compositeAlphaContrast('#f1f5f9', '#3b82f6', 1, '#1e293b')!).toBeCloseTo(
        contrastRatio('#f1f5f9', '#3b82f6')!,
        5
      );
    });
  });

  describe('generateOKLCHScale (Go parity with TestGenerateOKLCHScale_LuminanceAnchorsAcrossHues)', () => {
    const accents = [
      '#0d9488', // teal
      '#d97706', // amber
      '#eab308', // yellow
      '#3b82f6', // blue
      '#1e3a8a', // dark navy
      '#7c3aed', // violet
      '#dc2626', // red
      '#64748b', // slate
      '#555555', // neutral gray
    ];

    it.each(accents)(
      'produces monotonic 50..950 ramp within ±0.02 of luminance anchors for %s',
      (accent) => {
        const scale = generateOKLCHScale(accent);
        expect(scale).not.toBeNull();
        let prevY = 1.1;
        for (const anchor of OKLCH_SHADE_ANCHORS) {
          const hexVal = scale![anchor.step];
          expect(isValidHexColor(hexVal)).toBe(true);
          const y = relativeLuminance(hexVal)!;
          expect(y).toBeLessThan(prevY);
          prevY = y;
          expect(Math.abs(y - anchor.targetY)).toBeLessThanOrEqual(0.02);
        }
        expect(Object.keys(scale!)).toEqual([...SCALE_STEPS]);
      }
    );

    it('returns null for invalid hex colors', () => {
      expect(generateOKLCHScale('#fff')).toBeNull();
      expect(generateOKLCHScale('teal')).toBeNull();
    });
  });

  describe('resolveBrandingPalette (Go parity)', () => {
    it('returns stock defaults with no contrast failures when uncustomized', () => {
      const res = resolveBrandingPalette({});
      expect(res.hasCustomPalette).toBe(false);
      expect(res.checks).toHaveLength(0);
      expect(res.summary).toEqual({ total: 0, passed: 0, failed: 0, allPass: true });
      expect(res.light.primary).toBe('#3b82f6');
      expect(res.dark.primary).toBe('#60a5fa');
    });

    it('auto-selects dark foreground (#0f172a) for mid-tone accents in dark mode and passes all WCAG AA checks', () => {
      for (const accent of ['#0d9488', '#d97706', '#eab308', '#1e3a8a']) {
        const res = resolveBrandingPalette({ accentColor: accent });
        expect(res.hasCustomPalette).toBe(true);
        expect(res.syntaxErrors).toHaveLength(0);
        expect(res.summary.allPass).toBe(true);
        expect(res.summary.total).toBeGreaterThan(0);
        expect(res.dark.primary_text).toBe('#0f172a');
        expect(contrastRatio(res.light.primary_text, res.light.primary)!).toBeGreaterThanOrEqual(
          4.5
        );
        expect(contrastRatio(res.dark.primary_text, res.dark.primary)!).toBeGreaterThanOrEqual(4.5);
      }
    });

    it('matches all 9 WCAG AA rejection cases from Go TestValidateBranding_WCAGContrastRejections', () => {
      const cases: Array<{
        name: string;
        input: Parameters<typeof resolveBrandingPalette>[0];
        wantPathSub: string;
        wantMsgSub: string;
      }> = [
        {
          name: 'light primary low contrast on white surface',
          input: { palette: { light: { primary: '#eab308' } } },
          wantPathSub: 'server.hub.branding.palette.light.primary',
          wantMsgSub: 'minimum WCAG AA is 4.50:1',
        },
        {
          name: 'explicit white primary_text on bright dark-mode primary',
          input: { accentColor: '#d97706', palette: { dark: { primary_text: '#ffffff' } } },
          wantPathSub: 'server.hub.branding.palette.dark.primary_text',
          wantMsgSub: 'minimum WCAG AA is 4.50:1',
        },
        {
          name: 'light text_muted too faint against surface',
          input: { palette: { light: { text_muted: '#94a3b8' } } },
          wantPathSub: 'server.hub.branding.palette.light.text_muted',
          wantMsgSub: 'minimum WCAG AA is 4.50:1',
        },
        {
          name: 'dead-zone primary-600 fails Shoelace button contrast',
          input: { palette: { primary: { '600': '#777777' } } },
          wantPathSub: 'server.hub.branding.palette.primary.600',
          wantMsgSub: 'minimum WCAG AA is 4.50:1',
        },
        {
          name: 'bright primary-600 fails light Shoelace white-foreground contrast',
          input: { palette: { primary: { '600': '#eab308' } } },
          wantPathSub: 'server.hub.branding.palette.primary.600',
          wantMsgSub: 'minimum WCAG AA is 4.50:1',
        },
        {
          name: 'bright success-600 fails light Shoelace white-foreground contrast',
          input: { palette: { success: { '600': '#eab308' } } },
          wantPathSub: 'server.hub.branding.palette.success.600',
          wantMsgSub: 'minimum WCAG AA is 4.50:1',
        },
        {
          name: 'dark primary-300 fails dark Shoelace neutral-800 foreground contrast',
          input: { palette: { primary: { '300': '#1e3a8a' } } },
          wantPathSub: 'server.hub.branding.palette.primary.300',
          wantMsgSub: 'dark --sl-color-primary-600 (step 300)',
        },
        {
          name: 'dark primary-400 fails dark Shoelace hover neutral-800 foreground contrast',
          input: { palette: { primary: { '400': '#1e3a8a' } } },
          wantPathSub: 'server.hub.branding.palette.primary.400',
          wantMsgSub: 'minimum WCAG AA is 4.50:1',
        },
        {
          name: 'neutral-600 fails 3.0 UI border contrast on light surface',
          input: { palette: { neutral: { '600': '#cbd5e1' } } },
          wantPathSub: 'server.hub.branding.palette.neutral.600',
          wantMsgSub: '3.00:1',
        },
      ];

      for (const tc of cases) {
        const res = resolveBrandingPalette(tc.input);
        const failed = res.checks.filter((c) => !c.pass);
        expect(failed.length, tc.name).toBeGreaterThan(0);
        expect(res.summary.allPass, tc.name).toBe(false);
        const matched = failed.some(
          (c) => c.path.includes(tc.wantPathSub) && c.message.includes(tc.wantMsgSub)
        );
        expect(matched, `${tc.name}: got ${JSON.stringify(failed)}`).toBe(true);
      }
    });

    it('matches Go TestValidateBranding_DarkBadgeCompositeContrast (both branches)', () => {
      // Branch 1: custom success.300 fails both dark Shoelace button and dark badge composite contrast
      const res1 = resolveBrandingPalette({ palette: { success: { '300': '#334155' } } });
      const failed1 = res1.checks.filter((c) => !c.pass);
      expect(failed1).toHaveLength(2);
      expect(failed1.every((c) => c.path === 'server.hub.branding.palette.success.300')).toBe(true);
      expect(
        failed1.some((c) => c.message.includes('dark --sl-color-success-600 (step 300)'))
      ).toBe(true);
      expect(failed1.some((c) => c.message.includes('dark badge contrast'))).toBe(true);

      // Branch 2: custom lightish dark.surface flags dark badge contrast on .300
      const res2 = resolveBrandingPalette({
        palette: {
          dark: {
            bg: '#0f172a',
            surface: '#cbd5e1',
            text: '#0f172a',
            text_secondary: '#0f172a',
            text_muted: '#1e293b',
            primary: '#1d4ed8',
            primary_hover: '#1e40af',
            primary_active: '#1e3a8a',
            primary_text: '#ffffff',
          },
          neutral: { '400': '#334155' },
        },
      });
      const failed2 = res2.checks.filter((c) => !c.pass);
      expect(
        failed2.some((c) => c.path.endsWith('.300') && c.message.includes('dark badge contrast'))
      ).toBe(true);
    });

    it('promotes light.primary from grandfathered #3b82f6 to AA-passing primary-600 when primary_text alone is set', () => {
      const res = resolveBrandingPalette({ palette: { light: { primary_text: '#ffffff' } } });
      expect(res.summary.allPass).toBe(true);
      expect(res.light.primary).toBe(defaultPrimaryScale()['600']);
    });

    it('records syntaxErrors without throwing when accentColor is incomplete or invalid', () => {
      const res = resolveBrandingPalette({ accentColor: '#0d9' });
      expect(res.syntaxErrors).toHaveLength(1);
      expect(res.syntaxErrors[0].path).toBe('server.hub.branding.accent_color');
      expect(res.keyPairs.light).toHaveLength(3);
      expect(res.keyPairs.dark).toHaveLength(3);
      expect(res.keyPairs.light.every((p) => !p.enforced)).toBe(true);
      expect(res.keyPairs.dark.every((p) => !p.enforced)).toBe(true);
    });

    it('matches Go BrandingScale semantics by rejecting empty-string scale steps as invalid hex', () => {
      const res = resolveBrandingPalette({ palette: { primary: { '500': '' } } });
      expect(res.hasCustomPalette).toBe(true);
      expect(res.syntaxErrors).toEqual([
        {
          path: 'server.hub.branding.palette.primary.500',
          message: 'must be a 6-digit #RRGGBB hex color',
        },
      ]);
    });

    it('marks unenforced stock mode primary pairs as enforced=false when only the sibling mode is customized', () => {
      // Only dark.text customized -> neither light nor dark primary is recalculated or enforced
      const darkTextOnly = resolveBrandingPalette({ palette: { dark: { text: '#ffffff' } } });
      expect(darkTextOnly.summary.allPass).toBe(true);
      expect(darkTextOnly.keyPairs.light.every((p) => !p.enforced)).toBe(true);
      expect(darkTextOnly.keyPairs.dark.every((p) => !p.enforced)).toBe(true);

      // neutral.800 backs dark.surface (enforcing dark primary) but not light.bg/surface
      const neutral800 = resolveBrandingPalette({ palette: { neutral: { '800': '#202020' } } });
      expect(neutral800.summary.allPass).toBe(true);
      expect(neutral800.keyPairs.light.every((p) => !p.enforced)).toBe(true);
      expect(neutral800.keyPairs.dark.every((p) => p.enforced && p.pass)).toBe(true);
    });
  });

  describe('Go golden parity vectors (exact hex, semantic tokens, and error messages)', () => {
    it.each(Object.entries(golden.ramps))(
      'generateOKLCHScale(%s) matches Go GenerateOKLCHScale byte-for-byte',
      (accent, expectedScale) => {
        expect(generateOKLCHScale(accent)).toEqual(expectedScale);
      }
    );

    it.each(golden.scenarios)(
      'scenario "$name" matches Go ResolveBranding/ValidateBranding exactly',
      (scenario) => {
        const res = resolveBrandingPalette(scenario.input);
        const actualErrors = res.checks
          .filter((c) => !c.pass)
          .map((c) => `${c.path}|${c.message}`)
          .sort();
        expect(actualErrors).toEqual(scenario.errors);

        if (scenario.errors.length === 0) {
          // On rejected scenarios, Go's ResolveBranding falls back to DefaultResolvedBranding()
          // (hasCustomPalette: false), so only assert resolved tokens/flag when validation passes.
          expect(res.summary.allPass).toBe(true);
          expect(res.hasCustomPalette).toBe(scenario.hasCustomPalette);
          expect(res.light).toEqual(scenario.light);
          expect(res.dark).toEqual(scenario.dark);
        } else {
          expect(res.summary.allPass).toBe(false);
        }
      }
    );

    it.each(golden.derivedScenarios)(
      'derived scenario "$name" matches Go whole-palette derivation and WCAG matrix byte-for-byte',
      (scenario) => {
        const res = resolveBrandingPalette(scenario.input);
        const actualErrors = [
          ...res.syntaxErrors.map((e) => `${e.path}|${e.message}`),
          ...res.checks.filter((c) => !c.pass).map((c) => `${c.path}|${c.message}`),
        ].sort();
        expect(actualErrors).toEqual(scenario.errors);

        if (scenario.errors.length === 0) {
          expect(res.summary.allPass).toBe(true);
          expect(res.hasCustomPalette).toBe(scenario.hasCustomPalette);
          if (scenario.light) expect(res.light).toEqual(scenario.light);
          if (scenario.dark) expect(res.dark).toEqual(scenario.dark);
          if (scenario.scales) {
            for (const scale of SCALE_NAMES) {
              expect(res.scales[scale]).toEqual(scenario.scales[scale]);
            }
          }
        } else {
          expect(res.summary.allPass).toBe(false);
        }
      }
    );
  });

  describe('whole-palette derivation (paletteMode: "derived")', () => {
    it('keeps paletteMode "derived" inert when no accentColor or palette overrides are set', () => {
      const res = resolveBrandingPalette({ paletteMode: 'derived' });
      expect(res.hasCustomPalette).toBe(false);
      expect(res.isDerived).toBe(false);
      expect(res.checks).toHaveLength(0);
      expect(res.scales.neutral).toEqual(defaultNeutralScale());
    });

    it('rejects unknown paletteMode values via syntaxErrors', () => {
      const res = resolveBrandingPalette({ accentColor: '#0d9488', paletteMode: 'bogus' });
      expect(res.syntaxErrors).toContainEqual({
        path: 'server.hub.branding.palette_mode',
        message: 'must be "accent_only" or "derived"',
      });
      expect(res.isDerived).toBe(false);
    });

    it('generates monotonic luminance-anchored neutral steps for generateDerivedOKLCHScales', () => {
      const derived = generateDerivedOKLCHScales('#0d9488');
      expect(derived).not.toBeNull();
      let prevY = 1.1;
      for (const anchor of NEUTRAL_SHADE_ANCHORS) {
        const hexVal = derived!.neutral[anchor.step];
        expect(isValidHexColor(hexVal)).toBe(true);
        const y = relativeLuminance(hexVal)!;
        expect(y).toBeLessThan(prevY);
        prevY = y;
        expect(Math.abs(y - anchor.targetY)).toBeLessThanOrEqual(0.02);
      }
      expect(generateDerivedOKLCHScales('not-a-hex')).toBeNull();
    });

    it('activates full WCAG matrix in derived mode and preserves pre-override derivedScales/derivedLight/derivedDark', () => {
      const base = resolveBrandingPalette({ accentColor: '#0d9488', paletteMode: 'derived' });
      expect(base.isDerived).toBe(true);
      expect(base.summary.allPass).toBe(true);
      // Full matrix includes light+dark text*bg (24) + primary (10) + 5 ramps*5 checks (25) + 2 ui-border = 61 checks
      expect(base.checks.length).toBe(61);

      const withOverride = resolveBrandingPalette({
        accentColor: '#0d9488',
        paletteMode: 'derived',
        palette: {
          neutral: { '50': '#f0f5f4' },
          light: { bg: '#f4f7f6' },
          dark: { surface: '#162228' },
        },
      });
      expect(withOverride.isDerived).toBe(true);
      expect(withOverride.scales.neutral['50']).toBe('#f0f5f4');
      expect(withOverride.derivedScales.neutral['50']).toBe(base.scales.neutral['50']);
      expect(withOverride.light.bg).toBe('#f4f7f6');
      expect(withOverride.derivedLight.bg).toBe('#f0f5f4');
      expect(withOverride.dark.surface).toBe('#162228');
      expect(withOverride.derivedDark.surface).toBe(base.scales.neutral['800']);
    });

    it('leaves legacy accent_only and omitted paletteMode identical to pre-derivation behavior', () => {
      const legacyOmitted = resolveBrandingPalette({ accentColor: '#0d9488' });
      const legacyExplicit = resolveBrandingPalette({
        accentColor: '#0d9488',
        paletteMode: 'accent_only',
      });
      expect(legacyOmitted.isDerived).toBe(false);
      expect(legacyExplicit.isDerived).toBe(false);
      expect(legacyOmitted.scales).toEqual(legacyExplicit.scales);
      expect(legacyOmitted.light).toEqual(legacyExplicit.light);
      expect(legacyOmitted.dark).toEqual(legacyExplicit.dark);
      expect(legacyOmitted.checks).toEqual(legacyExplicit.checks);
      expect(legacyOmitted.scales.neutral).toEqual(defaultNeutralScale());
    });
  });
});
