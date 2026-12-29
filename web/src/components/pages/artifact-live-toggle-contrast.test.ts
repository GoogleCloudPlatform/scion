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
 * Pressed Live toggle contrast and focus-ring regression tests across light,
 * dark, and system-dark themes for both artifact-detail and standalone views
 * (ptone/scion#13267).
 */

import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, expect, it } from 'vitest';

import {
  block,
  contrast,
  decls,
  over,
  resolver,
  themeTokens,
} from './__fixtures__/theme-contrast.js';

const themeCss = readFileSync(resolve(__dirname, '../../styles/theme.css'), 'utf8');
const { light, dark } = themeTokens();
const systemDark = new Map([
  ...light,
  ...decls(block(themeCss, ":root:not([data-theme='light']) {")),
]);

const THEMES = [
  ['light', light],
  ['dark', dark],
  ['system dark', systemDark],
] as const;

const SURFACES = [
  ['artifact-detail.ts', resolve(__dirname, 'artifact-detail.ts')],
  ['artifact-standalone-view.ts', resolve(__dirname, '../shared/artifact-standalone-view.ts')],
] as const;

function parseRuleProps(cssBody: string): Map<string, string> {
  const out = new Map<string, string>();
  for (const m of cssBody.replace(/\/\*[\s\S]*?\*\//g, '').matchAll(/([\w-]+)\s*:\s*([^;]+);/g)) {
    out.set(m[1].trim(), m[2].trim());
  }
  return out;
}

function extractToken(value: string | undefined, prop: string, surface: string): string {
  expect(value, `${surface} missing ${prop}`).toBeDefined();
  const match = /^var\((--scion-[\w-]+)\)$/.exec(value!);
  expect(
    match,
    `${surface} ${prop} should reference a --scion-* token, got "${value}"`
  ).not.toBeNull();
  return match![1];
}

describe('pressed .live-toggle contrast and focus ring (ptone/scion#13267)', () => {
  for (const [surfaceName, filePath] of SURFACES) {
    const src = readFileSync(filePath, 'utf8');
    const pressedBody = block(src, ".live-toggle[aria-pressed='true'] {");
    const pressedProps = parseRuleProps(pressedBody);
    const focusBody = block(src, '.live-toggle:focus-visible,');
    const focusProps = parseRuleProps(focusBody);
    const dotBody = block(src, ".live-toggle[aria-pressed='true'] .live-dot {");
    const dotProps = parseRuleProps(dotBody);

    const fgToken = extractToken(pressedProps.get('color'), 'color', surfaceName);
    const bgToken = extractToken(pressedProps.get('background'), 'background', surfaceName);

    it(`${surfaceName} avoids fixed palette-scale background on pressed .live-toggle`, () => {
      expect(bgToken).not.toBe('--scion-success-50');
      expect(bgToken).toBe('--scion-success-bg');
      expect(fgToken).toBe('--scion-success-text');
    });

    for (const [themeName, vars] of THEMES) {
      it(`${surfaceName} pressed .live-toggle meets WCAG AA (>= 4.5:1) in ${themeName} theme`, () => {
        const get = resolver(vars);
        const fg = get(fgToken);
        const rawBg = get(bgToken);

        for (const containerToken of ['--scion-surface', '--scion-bg'] as const) {
          const effectiveBg = rawBg[3] < 1 ? over(rawBg, get(containerToken)) : rawBg;
          const ratio = contrast(fg, effectiveBg);
          expect(
            ratio,
            `${surfaceName} ${fgToken} on ${bgToken} over ${containerToken} (${themeName})`
          ).toBeGreaterThanOrEqual(4.5);
        }
      });

      it(`${surfaceName} .live-toggle:focus-visible ring is visible (>= 3:1) in ${themeName} theme`, () => {
        const outline = focusProps.get('outline') ?? '';
        expect(outline).toMatch(/2px solid var\(--scion-primary\)/);
        expect(focusProps.get('outline-offset')).toBe('2px');

        const get = resolver(vars);
        const ring = get('--scion-primary');
        for (const containerToken of ['--scion-surface', '--scion-bg'] as const) {
          expect(
            contrast(ring, get(containerToken)),
            `${surfaceName} focus ring over ${containerToken} (${themeName})`
          ).toBeGreaterThanOrEqual(3);
        }
      });
    }

    it(`${surfaceName} pressed .live-dot uses theme-aware --scion-status-success`, () => {
      expect(dotProps.get('background')).toBe('var(--scion-status-success)');
    });
  }
});
