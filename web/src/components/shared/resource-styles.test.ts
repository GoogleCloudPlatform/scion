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
import { resourceStyles } from './resource-styles.js';

function extractRuleBody(cssText: string, selector: string): string {
  const escaped = selector.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  const match = cssText.match(new RegExp(`(^|\\n)\\s*${escaped}\\s*\\{([^}]*)\\}`));
  expect(match, `expected CSS rule for ${selector}`).not.toBeNull();
  return match![2];
}

describe('resourceStyles table container', () => {
  it('allows horizontal scrolling while preserving the rounded border', () => {
    const body = extractRuleBody(resourceStyles.cssText, '.table-container');

    expect(body).toMatch(/overflow-x:\s*auto\s*;/);
    expect(body).not.toMatch(/(?:^|[;\s])overflow:\s*hidden\s*;/);
    expect(body).toMatch(/border:\s*1px solid var\(--scion-border,\s*#e2e8f0\)\s*;/);
    expect(body).toMatch(/border-radius:\s*var\(--scion-radius-lg,\s*0\.75rem\)\s*;/);
  });

  it('keeps truncation rules on wide value and description cells', () => {
    const valueBody = extractRuleBody(resourceStyles.cssText, '.value-cell');
    expect(valueBody).toMatch(/max-width:\s*300px\s*;/);
    expect(valueBody).toMatch(/overflow:\s*hidden\s*;/);
    expect(valueBody).toMatch(/text-overflow:\s*ellipsis\s*;/);
    expect(valueBody).toMatch(/white-space:\s*nowrap\s*;/);

    const descBody = extractRuleBody(resourceStyles.cssText, '.description-cell');
    expect(descBody).toMatch(/max-width:\s*200px\s*;/);
    expect(descBody).toMatch(/overflow:\s*hidden\s*;/);
    expect(descBody).toMatch(/text-overflow:\s*ellipsis\s*;/);
    expect(descBody).toMatch(/white-space:\s*nowrap\s*;/);
  });
});
