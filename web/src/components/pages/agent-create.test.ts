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
 * Scrollability and max-height invariants for the Create Agent page's task
 * textarea (#650).
 */

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import '@shoelace-style/shoelace/dist/components/textarea/textarea.js';
import { cssDeclaration, elementStyleRules } from './__fixtures__/css-rules.js';

vi.mock('../../utils/toast.js', () => ({ showToast: vi.fn() }));

describe('Create Agent page - task textarea scrollability (#650)', () => {
  beforeEach(() => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve({
          ok: true,
          status: 200,
          json: () =>
            Promise.resolve({ projects: [], brokers: [], templates: [], harnessConfigs: [] }),
        } as Response)
      )
    );
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    document.body.innerHTML = '';
  });

  it('caps auto-resizing sl-textarea height and enables vertical scrolling', async () => {
    await import('./agent-create.js');
    const rules = elementStyleRules('scion-page-agent-create');
    const textareaRule = rules.get("sl-textarea[resize='auto']::part(textarea)");
    expect(textareaRule).toBeDefined();
    expect(cssDeclaration(textareaRule, 'max-height')).toBeTruthy();
    expect(cssDeclaration(textareaRule, 'overflow-y')).toBe('auto');

    const adjusterRule = rules.get("sl-textarea[resize='auto']::part(textarea-adjuster)");
    expect(cssDeclaration(adjusterRule, 'max-height')).toBeTruthy();
  });

  it('renders #task with resize="auto" and exposes Shoelace textarea parts', async () => {
    await import('./agent-create.js');
    const el = document.createElement('scion-page-agent-create') as HTMLElement & {
      updateComplete: Promise<unknown>;
    };
    document.body.appendChild(el);

    const taskField = await vi.waitFor(async () => {
      await el.updateComplete;
      const field = el.shadowRoot?.querySelector('sl-textarea#task') as
        | (HTMLElement & { updateComplete?: Promise<unknown>; value: string })
        | null;
      expect(field).not.toBeNull();
      return field;
    });
    expect(taskField?.getAttribute('resize')).toBe('auto');

    await taskField?.updateComplete;
    expect(taskField?.shadowRoot?.querySelector('textarea[part="textarea"]')).not.toBeNull();
    expect(taskField?.shadowRoot?.querySelector('[part="textarea-adjuster"]')).not.toBeNull();
  });
});
