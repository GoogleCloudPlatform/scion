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

import { describe, it, expect, afterEach } from 'vitest';
import { readFileSync, readdirSync, statSync } from 'node:fs';
import { join, relative, resolve, sep } from 'node:path';
import { render } from 'lit';
import { resourceStyles, listPageStyles } from './resource-styles.js';
import { brokerAreaStyles } from './broker-area-styles.js';
import { decisionsPageSharedStyles, renderDecisionsErrorState } from './decisions-views.js';

const srcDir = resolve(__dirname, '../..');
const DESCENDANT_ERROR_ICON_RE = /\.error-state\s+sl-icon\b/;

function collectSourceFiles(dir: string): string[] {
  const out: string[] = [];
  for (const name of readdirSync(dir)) {
    const fullPath = join(dir, name);
    if (statSync(fullPath).isDirectory()) {
      out.push(...collectSourceFiles(fullPath));
    } else if (/\.(ts|css)$/.test(name) && !/\.test\.ts$/.test(name) && !/\.d\.ts$/.test(name)) {
      out.push(fullPath);
    }
  }
  return out;
}

describe('error-state decorative icon scoping', () => {
  let host: HTMLDivElement | null = null;

  afterEach(() => {
    host?.remove();
    host = null;
  });

  it('scopes shared style module error-state icon rules to direct children', () => {
    for (const [name, sheet] of [
      ['resourceStyles', resourceStyles],
      ['listPageStyles', listPageStyles],
      ['brokerAreaStyles', brokerAreaStyles],
      ['decisionsPageSharedStyles', decisionsPageSharedStyles],
    ] as const) {
      expect(sheet.cssText, `${name} should use .error-state > sl-icon`).toContain(
        '.error-state > sl-icon'
      );
      expect(sheet.cssText, `${name} must not use descendant .error-state sl-icon`).not.toMatch(
        DESCENDANT_ERROR_ICON_RE
      );
    }
  });

  it('forbids descendant .error-state sl-icon selectors anywhere in web/src', () => {
    const offenders: string[] = [];
    for (const file of collectSourceFiles(srcDir)) {
      const content = readFileSync(file, 'utf8');
      if (DESCENDANT_ERROR_ICON_RE.test(content)) {
        offenders.push(relative(srcDir, file).split(sep).join('/'));
      }
    }
    expect(offenders).toEqual([]);
  });

  it.each([
    ['resourceStyles', resourceStyles, '48px'],
    ['listPageStyles', listPageStyles, '48px'],
    ['brokerAreaStyles', brokerAreaStyles, '48px'],
    ['decisionsPageSharedStyles', decisionsPageSharedStyles, '40px'],
  ] as const)(
    'styles only the direct decorative icon and leaves Retry button icon unstyled (%s)',
    (_name, sheet, expectedDecorativeSize) => {
      host = document.createElement('div');
      const shadow = host.attachShadow({ mode: 'open' });
      const styleEl = document.createElement('style');
      styleEl.textContent = sheet.cssText;
      shadow.appendChild(styleEl);

      const container = document.createElement('div');
      shadow.appendChild(container);
      render(
        renderDecisionsErrorState({
          heading: 'Failed to load',
          message: 'Network error',
          retryAttr: 'data-retry-pending',
          showPrefixIcon: true,
          onRetry: () => {},
        }),
        container
      );
      document.body.appendChild(host);

      const errorState = shadow.querySelector('.error-state')!;
      const directIcons = Array.from(errorState.querySelectorAll(':scope > sl-icon'));
      const retryButtonIcon = errorState.querySelector('sl-button sl-icon');

      expect(directIcons).toHaveLength(1);
      expect(directIcons[0].getAttribute('name')).toBe('exclamation-triangle');
      expect(directIcons[0].matches('.error-state > sl-icon')).toBe(true);

      expect(retryButtonIcon).not.toBeNull();
      expect(retryButtonIcon!.getAttribute('name')).toBe('arrow-clockwise');
      expect(directIcons).not.toContain(retryButtonIcon);
      expect(retryButtonIcon!.matches('.error-state > sl-icon')).toBe(false);

      const decorativeStyle = window.getComputedStyle(directIcons[0]);
      const retryIconStyle = window.getComputedStyle(retryButtonIcon!);
      expect(decorativeStyle.fontSize).toBe(expectedDecorativeSize);
      expect(retryIconStyle.fontSize).not.toBe(expectedDecorativeSize);
    }
  );
});
