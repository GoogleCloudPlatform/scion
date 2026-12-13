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

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import { requestUrl } from '../../client/__fixtures__/request-url.js';
import { createInternals } from './__fixtures__/agent-create-internals.js';
import type { ScionAgentConfigForm } from '../shared/agent-config-form.js';

interface CreatePrivate extends HTMLElement {
  loading: boolean;
  name: string;
  projectId: string;
  harness: string;
  error: string | null;
  updateComplete: Promise<unknown>;
  handleSubmit(e: Event): Promise<void>;
}

let validateAgentSkillURIClient: typeof import('../shared/agent-config-form.js').validateAgentSkillURIClient;
let postBodies: Array<Record<string, unknown>> = [];

beforeAll(async () => {
  const formMod = await import('../shared/agent-config-form.js');
  validateAgentSkillURIClient = formMod.validateAgentSkillURIClient;
  await import('./agent-create.js');
});

afterEach(() => {
  document.body.innerHTML = '';
  vi.unstubAllGlobals();
  postBodies = [];
});

function stubFetch(): void {
  postBodies = [];
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      if (url.includes('/api/v1/agents') && init?.method === 'POST') {
        if (typeof init.body === 'string') {
          postBodies.push(JSON.parse(init.body) as Record<string, unknown>);
        }
        return Promise.resolve(
          new Response(JSON.stringify({ agent: { id: 'new-agent-1', phase: 'running' } }), {
            status: 201,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      let body: unknown = { projects: [], brokers: [], templates: [], harnessConfigs: [] };
      if (url.includes('/api/v1/projects?')) {
        body = { projects: [{ id: 'p1', name: 'P1' }] };
      } else if (url.includes('/api/v1/harness-configs')) {
        body = {
          harnessConfigs: [
            { name: 'claude', harness: 'claude' },
            { name: 'shell', harness: 'shell' },
          ],
        };
      } else if (url.includes('/settings/public')) {
        body = {};
      }
      return Promise.resolve(
        new Response(JSON.stringify(body), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    })
  );
}

async function settle(c: CreatePrivate): Promise<void> {
  await new Promise((r) => setTimeout(r, 0));
  const deadline = Date.now() + 2000;
  while (c.loading && Date.now() < deadline) {
    await new Promise((r) => setTimeout(r, 5));
    await c.updateComplete;
  }
  await new Promise((r) => setTimeout(r, 20));
  await c.updateComplete;
}

async function mountCreate(): Promise<{
  page: CreatePrivate;
  form: ScionAgentConfigForm;
}> {
  stubFetch();
  const el = document.createElement('scion-page-agent-create');
  document.body.appendChild(el);
  const page = createInternals<CreatePrivate>(el);
  await settle(page);
  page.name = 'skill-agent';
  page.projectId = 'p1';
  await page.updateComplete;
  const form = el.shadowRoot!.querySelector('scion-agent-config-form') as ScionAgentConfigForm;
  return { page, form };
}

type Valued = HTMLElement & { value: string };

async function addSkillRow(form: ScionAgentConfigForm, uri: string): Promise<HTMLElement> {
  const addBtn = form.shadowRoot!.querySelector<HTMLElement>('[data-testid="add-skill-btn"]');
  if (!addBtn) throw new Error('add-skill-btn not found');
  addBtn.click();
  await form.updateComplete;
  const rows = form.shadowRoot!.querySelectorAll<HTMLElement>('[data-testid="skill-row"]');
  const row = rows[rows.length - 1];
  const input = row.querySelector('sl-input') as Valued;
  input.value = uri;
  input.dispatchEvent(new Event('sl-input'));
  await form.updateComplete;
  return row;
}

describe('validateAgentSkillURIClient', () => {
  it('accepts valid supported URIs', () => {
    expect(validateAgentSkillURIClient('', false)).toBeNull();
    expect(validateAgentSkillURIClient('   ', false)).toBeNull();
    expect(validateAgentSkillURIClient('my-skill', false)).toBeNull();
    expect(validateAgentSkillURIClient('skill://scion/global/my-skill@^1.0', false)).toBeNull();
    expect(validateAgentSkillURIClient('gh://owner/repo/my-skill@main', false)).toBeNull();
    expect(
      validateAgentSkillURIClient('https://github.com/owner/repo/tree/main/skills/my-skill', false)
    ).toBeNull();
    expect(validateAgentSkillURIClient('gcp-skill://team-skills/code-review@v1', false)).toBeNull();
    expect(validateAgentSkillURIClient('gl://group/project/my-skill@main', true)).toBeNull();
  });

  it('rejects invalid and unsupported URIs', () => {
    expect(validateAgentSkillURIClient('file:///tmp/x', false)).toMatch(/Unsupported scheme/i);
    expect(validateAgentSkillURIClient('https://example.com/skill', false)).toMatch(
      /Unsupported URL host/i
    );
    expect(validateAgentSkillURIClient('scion://foo', false)).toMatch(/scion:\/\//i);
    expect(validateAgentSkillURIClient('gcp-skill://team/a/b', false)).toMatch(/gcp-skill/i);
    expect(validateAgentSkillURIClient('gcp-skill://team/skill@', false)).toMatch(/empty version/i);
    expect(validateAgentSkillURIClient('MySkill', false)).toMatch(/kebab-case/i);
    expect(validateAgentSkillURIClient('gl://group/project/my-skill@main', false)).toMatch(
      /Unsupported scheme/i
    );
  });
});

describe('Agent Create — Skills tab', () => {
  it('adds and removes skill rows, filters empty rows, and submits config.skills on POST', async () => {
    const { page, form } = await mountCreate();

    expect(form.shadowRoot!.querySelector('[data-testid="tab-skills"]')).not.toBeNull();

    await addSkillRow(form, '  gh://org/repo/review@main  ');
    const secondRow = await addSkillRow(form, 'skill://scion/global/to-remove');
    await addSkillRow(form, '   '); // blank row should be ignored
    await addSkillRow(form, 'gcp-skill://team-skills/audit@v1');

    // Remove the second row
    const removeBtn = secondRow.querySelector<HTMLElement>('sl-icon-button');
    expect(removeBtn).not.toBeNull();
    removeBtn!.click();
    await form.updateComplete;

    await page.handleSubmit(new Event('click'));

    expect(page.error).toBeNull();
    expect(postBodies).toHaveLength(1);
    const cfg = postBodies[0].config as Record<string, unknown>;
    expect(cfg).toBeDefined();
    expect(cfg.skills).toEqual([
      { uri: 'gh://org/repo/review@main' },
      { uri: 'gcp-skill://team-skills/audit@v1' },
    ]);
  });

  it('omits config.skills when no skills are entered', async () => {
    const { page, form } = await mountCreate();
    await addSkillRow(form, '   ');

    await page.handleSubmit(new Event('click'));

    expect(page.error).toBeNull();
    expect(postBodies).toHaveLength(1);
    expect(postBodies[0].config).toBeUndefined();
  });

  it('shows inline validation hint on blur and blocks submit on invalid URI', async () => {
    const { page, form } = await mountCreate();

    const row = await addSkillRow(form, 'file:///tmp/my-skill');
    const input = row.querySelector('sl-input') as Valued;
    input.dispatchEvent(new Event('sl-blur'));
    await form.updateComplete;

    const errEl = form.shadowRoot!.querySelector('[data-testid="skill-row-error"]');
    expect(errEl?.textContent).toMatch(/Unsupported scheme/i);

    await page.handleSubmit(new Event('click'));
    expect(postBodies).toHaveLength(0);
    expect(page.error).toMatch(/Unsupported scheme/i);

    // Fix the URI and confirm the error clears and submit succeeds
    input.value = 'skill://scion/global/valid-skill';
    input.dispatchEvent(new Event('sl-input'));
    await form.updateComplete;
    expect(form.shadowRoot!.querySelector('[data-testid="skill-row-error"]')).toBeNull();

    await page.handleSubmit(new Event('click'));
    expect(page.error).toBeNull();
    expect(postBodies).toHaveLength(1);
  });

  it('hides Skills tab and omits config.skills when a shell harness is selected', async () => {
    const { page, form } = await mountCreate();
    await addSkillRow(form, 'gh://org/repo/review@main');

    page.harness = 'shell';
    await page.updateComplete;
    await form.updateComplete;

    expect(form.shadowRoot!.querySelector('[data-testid="tab-skills"]')).toBeNull();
    expect(form.collectConfigPatch().skills).toBeUndefined();

    await page.handleSubmit(new Event('click'));
    expect(page.error).toBeNull();
    expect(postBodies).toHaveLength(1);
    expect(postBodies[0].config).toBeUndefined();
  });

  it('does not render Skills tab in edit mode', async () => {
    const form = document.createElement('scion-agent-config-form') as ScionAgentConfigForm;
    form.mode = 'edit';
    document.body.appendChild(form);
    await form.updateComplete;

    expect(form.shadowRoot!.querySelector('[data-testid="tab-skills"]')).toBeNull();
    expect(form.shadowRoot!.querySelector('[data-testid="skills-tab"]')).toBeNull();
  });
});
