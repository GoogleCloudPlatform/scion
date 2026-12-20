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
 * Template field hint on the Create Agent page: shows the selected template's
 * description when present, falls back to the generic hint otherwise, updates
 * on selection changes, and keeps the templates-load-failed error at highest
 * priority.
 */

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { requestUrl } from '../../client/__fixtures__/request-url.js';

interface TemplateFixture {
  id: string;
  name: string;
  slug: string;
  scope: string;
  description?: string;
}

let templatesFixture: TemplateFixture[] = [];
let templatesStatus = 200;

beforeEach(() => {
  templatesFixture = [
    {
      id: 't-default',
      name: 'default',
      slug: 'default',
      scope: 'global',
      description: 'General-purpose development environment.',
    },
    {
      id: 't-reviewer',
      name: 'reviewer',
      slug: 'reviewer',
      scope: 'global',
      description: 'Read-only code review workspace.',
    },
    {
      id: 't-bare',
      name: 'bare',
      slug: 'bare',
      scope: 'global',
    },
    {
      id: 't-blank',
      name: 'blank',
      slug: 'blank',
      scope: 'global',
      description: '   ',
    },
  ];
  templatesStatus = 200;

  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL) => {
      const url = requestUrl(input);
      if (url.includes('/api/v1/templates')) {
        return Promise.resolve(
          new Response(JSON.stringify({ templates: templatesFixture }), {
            status: templatesStatus,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(
        new Response(
          JSON.stringify({
            projects: url.includes('/api/v1/projects?') ? [{ id: 'p1', name: 'P1' }] : [],
            brokers: [{ id: 'b1', name: 'B1' }],
            harnessConfigs: [],
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );
    })
  );
  vi.spyOn(console, 'error').mockImplementation(() => {});
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  document.body.innerHTML = '';
});

type CreateEl = HTMLElement & {
  updateComplete: Promise<unknown>;
  loading: boolean;
  templateId: string;
  templatesLoadFailed: boolean;
};

async function mount(): Promise<CreateEl> {
  await import('./agent-create.js');
  const el = document.createElement('scion-page-agent-create') as CreateEl;
  document.body.appendChild(el);
  await vi.waitFor(() => expect(el.loading).toBe(false));
  await el.updateComplete;
  return el;
}

function templateHintText(el: HTMLElement): string {
  const select = el.shadowRoot?.querySelector('sl-select#template');
  const field = select?.closest('.form-field');
  return field?.querySelector('.hint')?.textContent?.trim() ?? '';
}

async function selectTemplate(el: CreateEl, id: string): Promise<void> {
  const select = el.shadowRoot?.querySelector('sl-select#template') as
    | (HTMLElement & { value: string })
    | null;
  expect(select).not.toBeNull();
  select!.value = id;
  select!.dispatchEvent(new Event('sl-change'));
  await el.updateComplete;
}

describe('Create Agent template hint', () => {
  it('shows the preselected default template description below the Template field', async () => {
    const el = await mount();

    expect(el.templateId).toBe('t-default');
    expect(templateHintText(el)).toBe('General-purpose development environment.');
  });

  it('falls back to the generic hint when the selected template has no description', async () => {
    templatesFixture = [{ id: 't-bare', name: 'default', slug: 'default', scope: 'global' }];
    const el = await mount();

    expect(el.templateId).toBe('t-bare');
    expect(templateHintText(el)).toBe('Agent configuration template.');
  });

  it('falls back to the generic hint when no template is selected', async () => {
    templatesFixture = [];
    const el = await mount();

    expect(el.templateId).toBe('');
    expect(templateHintText(el)).toBe('Agent configuration template.');
  });

  it('updates the hint whenever the template selection changes', async () => {
    const el = await mount();

    expect(templateHintText(el)).toBe('General-purpose development environment.');

    await selectTemplate(el, 't-reviewer');
    expect(templateHintText(el)).toBe('Read-only code review workspace.');

    await selectTemplate(el, 't-bare');
    expect(templateHintText(el)).toBe('Agent configuration template.');

    await selectTemplate(el, 't-blank');
    expect(templateHintText(el)).toBe('Agent configuration template.');

    await selectTemplate(el, 't-default');
    expect(templateHintText(el)).toBe('General-purpose development environment.');
  });

  it('keeps the templates-load-failed error hint at highest priority', async () => {
    templatesStatus = 500;
    const el = await mount();

    expect(templateHintText(el)).toBe('Could not load templates. Reload the page to try again.');
  });

  it('shows the templates-load-failed error hint even if a template with description is selected', async () => {
    const el = await mount();

    expect(templateHintText(el)).toBe('General-purpose development environment.');
    el.templatesLoadFailed = true;
    await el.updateComplete;

    expect(templateHintText(el)).toBe('Could not load templates. Reload the page to try again.');
  });
});
