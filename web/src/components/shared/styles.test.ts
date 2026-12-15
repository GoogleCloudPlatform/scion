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
 * Shared style contracts for bounded, vertically scrollable `<sl-textarea
 * resize="auto">` controls across components (#650).
 */

import { describe, it, expect } from 'vitest';
import { readFileSync, readdirSync, statSync } from 'node:fs';
import { join, relative, resolve, sep } from 'node:path';
import { cssDeclaration, elementStyleRules, styleRules } from '../pages/__fixtures__/css-rules.js';
import { autoResizeTextareaStyles } from './styles.js';

const componentsDir = resolve(__dirname, '..');

function walkComponentSources(dir: string): string[] {
  const out: string[] = [];
  for (const name of readdirSync(dir)) {
    if (name === '__fixtures__') continue;
    const full = join(dir, name);
    if (statSync(full).isDirectory()) {
      out.push(...walkComponentSources(full));
    } else if (/\.ts$/.test(name) && !/\.test\.ts$/.test(name) && !/\.d\.ts$/.test(name)) {
      out.push(full);
    }
  }
  return out.sort();
}

/**
 * Extract `<sl-textarea ...>` opening tags from a TypeScript/Lit source file
 * without truncating at `>` inside quoted strings or `${...}` expressions
 * (for example arrow handlers like `@sl-input=${(e: Event) => ...}`).
 */
function extractSlTextareaOpeningTags(source: string): string[] {
  // Strip block and line comments outside templates isn't perfect in raw JS,
  // so only ignore `<sl-textarea` inside JSDoc `/* ... */` blocks where
  // documentation snippets like `<sl-textarea resize="auto">` appear.
  const stripped = source.replace(/\/\*[\s\S]*?\*\//g, '');
  const tags: string[] = [];
  let i = 0;
  while (i < stripped.length) {
    const start = stripped.indexOf('<sl-textarea', i);
    if (start < 0) break;
    const afterName = start + '<sl-textarea'.length;
    if (afterName < stripped.length && /[a-zA-Z0-9_-]/.test(stripped[afterName])) {
      i = afterName;
      continue;
    }
    let j = afterName;
    let quote: string | null = null;
    let braceDepth = 0;
    while (j < stripped.length) {
      const ch = stripped[j];
      if (quote !== null) {
        if (ch === '\\' && j + 1 < stripped.length) {
          j += 2;
          continue;
        }
        if (ch === quote) quote = null;
        j++;
        continue;
      }
      if (ch === "'" || ch === '"' || ch === '`') {
        quote = ch;
        j++;
        continue;
      }
      if (ch === '$' && j + 1 < stripped.length && stripped[j + 1] === '{') {
        braceDepth++;
        j += 2;
        continue;
      }
      if (braceDepth > 0) {
        if (ch === '{') braceDepth++;
        else if (ch === '}') braceDepth--;
        j++;
        continue;
      }
      if (ch === '>') {
        tags.push(stripped.slice(start, j + 1));
        j++;
        break;
      }
      j++;
    }
    i = j;
  }
  return tags;
}

/** Components with bespoke desktop+mobile composer cap rules instead of `autoResizeTextareaStyles`. */
const BESPOKE_BOUNDED_COMPONENTS = new Map<string, [string, () => Promise<unknown>]>([
  [
    'shared/chat/chat-composer.ts',
    ['scion-chat-composer', (): Promise<unknown> => import('./chat/chat-composer.js')],
  ],
]);

describe('autoResizeTextareaStyles (#650)', () => {
  it('bounds both textarea and textarea-adjuster parts and enables overflow-y: auto', () => {
    const rules = styleRules(autoResizeTextareaStyles.cssText);
    const textareaRule = rules.get("sl-textarea[resize='auto']::part(textarea)");
    expect(textareaRule).toBeDefined();
    expect(cssDeclaration(textareaRule, 'max-height')).toBeTruthy();
    expect(cssDeclaration(textareaRule, 'overflow-y')).toBe('auto');

    const adjusterRule = rules.get("sl-textarea[resize='auto']::part(textarea-adjuster)");
    expect(adjusterRule).toBeDefined();
    expect(cssDeclaration(adjusterRule, 'max-height')).toBeTruthy();
  });

  it('extracts opening tags past arrow handlers and template expressions', () => {
    const sample = `
      html\`<sl-textarea
        id="task"
        @sl-input=\${(e: Event) => {
          this.task = (e.target as HTMLTextAreaElement).value;
        }}
        resize="auto"
      ></sl-textarea>\`
    `;
    const tags = extractSlTextareaOpeningTags(sample);
    expect(tags).toHaveLength(1);
    expect(tags[0]).toContain('resize="auto"');
  });

  it('covers every component rendering an auto-resizing <sl-textarea> and rejects .resize= bindings', async () => {
    const missing: string[] = [];
    const propertyBound: string[] = [];
    const checkedBespoke = new Set<string>();

    for (const file of walkComponentSources(componentsDir)) {
      const text = readFileSync(file, 'utf8');
      const rel = relative(componentsDir, file).split(sep).join('/');
      const slTextareas = extractSlTextareaOpeningTags(text);

      for (const tag of slTextareas) {
        if (/(?:^|\s)\.resize\s*=/.test(tag)) {
          propertyBound.push(rel);
        }
      }

      const hasAutoResize = slTextareas.some((tag) =>
        /(?:^|\s)resize=(?:"auto"|'auto'|\$\{)/.test(tag)
      );
      if (!hasAutoResize) continue;

      if (text.includes('autoResizeTextareaStyles')) continue;

      const bespoke = BESPOKE_BOUNDED_COMPONENTS.get(rel);
      if (!bespoke) {
        missing.push(rel);
        continue;
      }

      const [tagName, load] = bespoke;
      await load();
      const rules = elementStyleRules(tagName);
      // Verify unconditional top-level rules (not @media-prefixed keys) bound
      // both textarea and textarea-adjuster and enable vertical scrolling.
      const topLevelTextarea = [...rules.entries()].find(
        ([key]) => !key.startsWith('@') && key.endsWith('::part(textarea)')
      )?.[1];
      const topLevelAdjuster = [...rules.entries()].find(
        ([key]) => !key.startsWith('@') && key.endsWith('::part(textarea-adjuster)')
      )?.[1];
      expect(cssDeclaration(topLevelTextarea, 'max-height')).toBeTruthy();
      expect(cssDeclaration(topLevelTextarea, 'overflow-y')).toBe('auto');
      expect(cssDeclaration(topLevelAdjuster, 'max-height')).toBeTruthy();
      checkedBespoke.add(rel);
    }

    expect(propertyBound).toEqual([]);
    expect(missing).toEqual([]);
    expect([...checkedBespoke]).toEqual([...BESPOKE_BOUNDED_COMPONENTS.keys()]);
  });

  it.each<[string, () => Promise<unknown>]>([
    [
      'scion-trigger-preview-dialog',
      (): Promise<unknown> => import('../triggers/trigger-preview-dialog.js'),
    ],
    ['scion-reincarnate-dialog', (): Promise<unknown> => import('./reincarnate-dialog.js')],
    ['scion-trigger-where-editor', (): Promise<unknown> => import('../triggers/where-editor.js')],
    ['scion-trigger-action-editor', (): Promise<unknown> => import('../triggers/action-editor.js')],
    [
      'scion-github-comment-editor',
      (): Promise<unknown> => import('../triggers/github/github-comment-editor.js'),
    ],
    [
      'scion-github-action-options',
      (): Promise<unknown> => import('../triggers/github/github-action-options.js'),
    ],
    ['scion-invite-users-dialog', (): Promise<unknown> => import('./invite-users-dialog.js')],
    [
      'scion-page-admin-access-boundary-editor',
      (): Promise<unknown> => import('../pages/admin-access-boundary-editor.js'),
    ],
    [
      'scion-page-admin-server-config',
      (): Promise<unknown> => import('../pages/admin-server-config.js'),
    ],
    [
      'scion-page-admin-maintenance',
      (): Promise<unknown> => import('../pages/admin-maintenance.js'),
    ],
  ])(
    'applies bounded scrollable textarea styles on %s',
    async (tagName: string, load: () => Promise<unknown>): Promise<void> => {
      await load();
      const rules = elementStyleRules(tagName);
      const textareaRule = rules.get("sl-textarea[resize='auto']::part(textarea)");
      expect(textareaRule).toBeDefined();
      expect(cssDeclaration(textareaRule, 'max-height')).toBeTruthy();
      expect(cssDeclaration(textareaRule, 'overflow-y')).toBe('auto');

      const adjusterRule = rules.get("sl-textarea[resize='auto']::part(textarea-adjuster)");
      expect(adjusterRule).toBeDefined();
      expect(cssDeclaration(adjusterRule, 'max-height')).toBeTruthy();
    }
  );
});
