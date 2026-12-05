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
 * Default Branch view/edit control in project settings (ptone/scion#1531).
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import { validateDefaultBranchInput } from './project-settings.js';

interface MockProject {
  id: string;
  name: string;
  slug: string;
  gitRemote?: string;
  labels?: Record<string, string>;
  _capabilities?: { actions: string[] };
}

let currentProject: MockProject;
let patchStatus = 200;
let patchResponseBody: unknown = null;
let patchResponseCapabilities: { actions: string[] } | undefined;
let patchCalls: Array<{ url: string; method: string; body: unknown }> = [];

function json(body: unknown, status = 200): Promise<Response> {
  return Promise.resolve(
    new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    })
  );
}

function handler(url: string | URL | Request, init?: RequestInit): Promise<Response> {
  const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
  const method = (init?.method ?? 'GET').toUpperCase();

  if (path.includes('/settings/resolved')) {
    return json({ project: {}, settings: {} });
  }
  if (path.includes('/templates')) {
    return json({ templates: [], page: 1, pageSize: 100, total: 0 });
  }
  if (path.match(/\/api\/v1\/projects\/[^/?]+($|\?)/)) {
    if (method === 'PATCH') {
      const parsed = typeof init?.body === 'string' ? (JSON.parse(init.body) as unknown) : null;
      patchCalls.push({ url: path, method, body: parsed });
      if (patchStatus >= 400) {
        return json(
          patchResponseBody ?? { error: { code: 'validation_error', message: 'Invalid branch' } },
          patchStatus
        );
      }
      const nextLabels = { ...(currentProject.labels ?? {}) };
      const reqLabels = (parsed as { labels?: Record<string, string | null> })?.labels ?? {};
      for (const [k, v] of Object.entries(reqLabels)) {
        if (v === null || v === '') {
          delete nextLabels[k];
        } else {
          nextLabels[k] = v;
        }
      }
      currentProject = { ...currentProject, labels: nextLabels };
      // Simulate Hub PATCH omitting _capabilities by default to test capability preservation,
      // or returning updated _capabilities when configured.
      const { _capabilities: _omit, ...wireProject } = currentProject;
      const responseProject = patchResponseCapabilities
        ? { ...wireProject, _capabilities: patchResponseCapabilities }
        : wireProject;
      return json(responseProject, patchStatus);
    }
    return json(currentProject);
  }
  return json({});
}

type SettingsEl = HTMLElement & {
  projectId: string;
  updateComplete: Promise<unknown>;
};

async function mount(): Promise<SettingsEl> {
  const el = document.createElement('scion-page-project-settings') as SettingsEl;
  el.projectId = currentProject.id;
  document.body.appendChild(el);
  await vi.waitFor(() => {
    const h2 = el.shadowRoot?.querySelector('h2');
    expect(h2?.textContent).toContain('Configuration');
  });
  await el.updateComplete;
  return el;
}

describe('validateDefaultBranchInput', () => {
  it('accepts empty string and valid branch names', () => {
    expect(validateDefaultBranchInput('')).toBeNull();
    expect(validateDefaultBranchInput('   ')).toBeNull();
    expect(validateDefaultBranchInput('main')).toBeNull();
    expect(validateDefaultBranchInput('release/v1.2_beta-3')).toBeNull();
    expect(validateDefaultBranchInput('a'.repeat(200))).toBeNull();
  });

  it('rejects option injection and invalid git ref names', () => {
    expect(validateDefaultBranchInput('--upload-pack=touch /tmp/pwned')).not.toBeNull();
    expect(validateDefaultBranchInput('-foo')).not.toBeNull();
    expect(validateDefaultBranchInput('a..b')).not.toBeNull();
    expect(validateDefaultBranchInput('main@{0}')).not.toBeNull();
    expect(validateDefaultBranchInput('a//b')).not.toBeNull();
    expect(validateDefaultBranchInput('my branch')).not.toBeNull();
    expect(validateDefaultBranchInput('foo/')).not.toBeNull();
    expect(validateDefaultBranchInput('foo.')).not.toBeNull();
    expect(validateDefaultBranchInput('foo.lock')).not.toBeNull();
    expect(validateDefaultBranchInput('a/.hidden')).not.toBeNull();
    expect(validateDefaultBranchInput('HEAD')).not.toBeNull();
    expect(validateDefaultBranchInput('a'.repeat(40))).not.toBeNull();
    expect(validateDefaultBranchInput('f'.repeat(64))).not.toBeNull();
    expect(validateDefaultBranchInput('b'.repeat(201))).not.toBeNull();
  });
});

describe('project settings Default Branch control', () => {
  beforeAll(async () => {
    vi.stubGlobal('fetch', vi.fn(handler));
    await import('./project-settings.js');
  }, 30_000);

  beforeEach(() => {
    patchStatus = 200;
    patchResponseBody = null;
    patchResponseCapabilities = undefined;
    patchCalls = [];
    currentProject = {
      id: 'proj-git',
      name: 'Git Project',
      slug: 'git-project',
      gitRemote: 'github.com/org/repo',
      labels: { 'scion.dev/default-branch': 'main', team: 'core' },
      _capabilities: { actions: ['read', 'update', 'manage'] },
    };
    vi.stubGlobal('fetch', vi.fn(handler));
    vi.spyOn(console, 'error').mockImplementation(() => {});
  });

  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('is hidden for non-git projects', async () => {
    currentProject = {
      id: 'proj-plain',
      name: 'Plain Project',
      slug: 'plain-project',
      _capabilities: { actions: ['read', 'update', 'manage'] },
    };
    const el = await mount();
    expect(el.shadowRoot?.querySelector('[data-testid="default-branch-field"]')).toBeNull();
  });

  it('renders read-only without Save button when update capability is absent', async () => {
    currentProject._capabilities = { actions: ['read'] };
    const el = await mount();
    const field = el.shadowRoot?.querySelector('[data-testid="default-branch-field"]');
    expect(field).not.toBeNull();

    const input = field?.querySelector('sl-input');
    expect(input?.getAttribute('label')).toBe('Default Branch');
    expect(input?.hasAttribute('disabled')).toBe(true);
    expect(field?.querySelector('sl-button')).toBeNull();
  });

  it('saves a new branch via PATCH and preserves capabilities', async () => {
    const el = await mount();
    const field = el.shadowRoot?.querySelector('[data-testid="default-branch-field"]');
    const input = field?.querySelector('sl-input') as HTMLElement & { value: string };
    const button = field?.querySelector('sl-button') as HTMLElement;

    expect(button.hasAttribute('disabled')).toBe(true);

    input.value = 'develop';
    input.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(button.hasAttribute('disabled')).toBe(false);
    button.click();

    await vi.waitFor(() => {
      expect(field?.textContent).toContain('Default branch saved (develop).');
    });
    expect(patchCalls[0]).toEqual({
      url: '/api/v1/projects/proj-git',
      method: 'PATCH',
      body: { labels: { 'scion.dev/default-branch': 'develop' } },
    });
    // Capabilities must be preserved so Save button remains rendered
    expect(field?.querySelector('sl-button')).not.toBeNull();
  });

  it('prefers _capabilities returned in the PATCH response over stale local ones', async () => {
    patchResponseCapabilities = { actions: ['read'] };
    const el = await mount();
    const field = el.shadowRoot?.querySelector('[data-testid="default-branch-field"]');
    const input = field?.querySelector('sl-input') as HTMLElement & { value: string };
    const button = field?.querySelector('sl-button') as HTMLElement;

    input.value = 'develop';
    input.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;
    button.click();

    await vi.waitFor(() => {
      expect(field?.textContent).toContain('Default branch saved (develop).');
    });
    // Updated capabilities dropped 'update', so Save button is removed and input becomes disabled
    expect(field?.querySelector('sl-button')).toBeNull();
    expect(input.hasAttribute('disabled')).toBe(true);
  });

  it('clears default branch with JSON null when input is emptied', async () => {
    const el = await mount();
    const field = el.shadowRoot?.querySelector('[data-testid="default-branch-field"]');
    const input = field?.querySelector('sl-input') as HTMLElement & { value: string };
    const button = field?.querySelector('sl-button') as HTMLElement;

    input.value = '';
    input.dispatchEvent(new Event('sl-clear', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(button.hasAttribute('disabled')).toBe(false);
    button.click();

    await vi.waitFor(() => {
      expect(field?.textContent).toContain('Default branch cleared (defaults to main).');
    });
    expect(patchCalls[0].body).toEqual({ labels: { 'scion.dev/default-branch': null } });
  });

  it('blocks invalid branch names client-side before calling PATCH', async () => {
    const el = await mount();
    const field = el.shadowRoot?.querySelector('[data-testid="default-branch-field"]');
    const input = field?.querySelector('sl-input') as HTMLElement & { value: string };
    const button = field?.querySelector('sl-button') as HTMLElement;

    input.value = '--upload-pack=evil';
    input.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(button.hasAttribute('disabled')).toBe(true);
    expect(field?.querySelector('[role="alert"]')?.textContent).toContain(
      'must start with a letter or digit'
    );
    expect(patchCalls.length).toBe(0);
  });

  it('displays server 400 validation errors', async () => {
    patchStatus = 400;
    patchResponseBody = {
      error: {
        code: 'validation_error',
        message: 'Invalid scion.dev/default-branch label: invalid branch name',
      },
    };
    const el = await mount();
    const field = el.shadowRoot?.querySelector('[data-testid="default-branch-field"]');
    const input = field?.querySelector('sl-input') as HTMLElement & { value: string };
    const button = field?.querySelector('sl-button') as HTMLElement;

    input.value = 'staging';
    input.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;
    button.click();

    await vi.waitFor(() => {
      expect(field?.querySelector('[role="alert"]')?.textContent).toContain(
        'Invalid scion.dev/default-branch label'
      );
    });
  });

  it('syncs the live .value property and saves on Enter when enabled', async () => {
    const el = await mount();
    const field = el.shadowRoot?.querySelector('[data-testid="default-branch-field"]');
    const input = field?.querySelector('sl-input') as HTMLElement & { value: string };

    expect(input.value).toBe('main');

    input.value = 'release/v3';
    input.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;

    input.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, composed: true })
    );

    await vi.waitFor(() => {
      expect(patchCalls.length).toBe(1);
    });
    expect(patchCalls[0].body).toEqual({
      labels: { 'scion.dev/default-branch': 'release/v3' },
    });
  });
});
