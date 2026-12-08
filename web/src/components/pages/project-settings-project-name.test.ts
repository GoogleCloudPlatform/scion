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
 * Editable Project Name control in project settings (ptone/scion#79).
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import { slugifyProjectName, validateProjectNameInput } from './project-settings.js';
import { PAGE_TITLE_EVENT, type PageTitleDetail } from '../../client/page-title.js';
import { stateManager } from '../../client/state.js';

interface MockProject {
  id: string;
  name: string;
  slug: string;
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
        if (patchResponseBody === '') {
          return Promise.resolve(new Response('', { status: patchStatus }));
        }
        return json(
          patchResponseBody ?? {
            error: { code: 'validation_error', message: 'Invalid project name' },
          },
          patchStatus
        );
      }
      const req = (parsed ?? {}) as { name?: string; slug?: string };
      currentProject = {
        ...currentProject,
        name: req.name ?? currentProject.name,
        slug: req.slug ?? currentProject.slug,
      };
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

describe('slugifyProjectName', () => {
  it('mirrors api.Slugify for normal names, accents, punctuation, and length cap', () => {
    expect(slugifyProjectName('My Project')).toBe('my-project');
    expect(slugifyProjectName('  Café  &  Bar! ')).toBe('cafe-bar');
    expect(slugifyProjectName('a---b___c')).toBe('a-b-c');
    expect(slugifyProjectName('!!!')).toBe('');
    expect(slugifyProjectName(`${'a'.repeat(62)}-b`)).toBe('a'.repeat(62));
    expect(slugifyProjectName('a'.repeat(80))).toBe('a'.repeat(63));
  });
});

describe('validateProjectNameInput', () => {
  it('accepts valid project names', () => {
    expect(validateProjectNameInput('Payments API')).toBeNull();
    expect(validateProjectNameInput('  project-1  ')).toBeNull();
    expect(validateProjectNameInput('Über Cool')).toBeNull();
  });

  it('rejects empty, whitespace-only, and non-alphanumeric names', () => {
    expect(validateProjectNameInput('')).toBe('Project name cannot be empty.');
    expect(validateProjectNameInput('   ')).toBe('Project name cannot be empty.');
    expect(validateProjectNameInput('---')).toBe(
      'Project name must contain at least one letter or digit.'
    );
    expect(validateProjectNameInput('!!! @@@')).toBe(
      'Project name must contain at least one letter or digit.'
    );
  });
});

describe('project settings Project Name control', () => {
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
      id: 'proj-rename',
      name: 'Alpha Project',
      slug: 'alpha-project',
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

  it('renders read-only without Save button when update capability is absent', async () => {
    currentProject._capabilities = { actions: ['read'] };
    const el = await mount();
    const field = el.shadowRoot?.querySelector('[data-testid="project-name-field"]');
    expect(field).not.toBeNull();

    const input = field?.querySelector('sl-input') as HTMLElement & { value: string };
    expect(input?.getAttribute('label')).toBe('Project Name');
    expect(input?.value).toBe('Alpha Project');
    expect(input?.hasAttribute('disabled')).toBe(true);
    expect(field?.querySelector('sl-button')).toBeNull();
  });

  it('renames project via PATCH, updates header/title/state immediately, and preserves capabilities', async () => {
    const titleEvents: PageTitleDetail[] = [];
    const onTitle = (e: Event): void => {
      titleEvents.push((e as CustomEvent<PageTitleDetail>).detail);
    };
    document.body.addEventListener(PAGE_TITLE_EVENT, onTitle);

    try {
      const el = await mount();
      const field = el.shadowRoot?.querySelector('[data-testid="project-name-field"]');
      const input = field?.querySelector('sl-input') as HTMLElement & { value: string };
      const button = field?.querySelector('sl-button') as HTMLElement;

      expect(input.value).toBe('Alpha Project');
      expect(button.hasAttribute('disabled')).toBe(true);
      expect(field?.textContent).toContain('alpha-project');

      input.value = '  Beta Platform  ';
      input.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
      await el.updateComplete;

      expect(button.hasAttribute('disabled')).toBe(false);
      expect(field?.textContent).toContain('beta-platform');
      button.click();

      await vi.waitFor(() => {
        expect(field?.textContent).toContain(
          'Project renamed to Beta Platform (slug: beta-platform).'
        );
      });
      expect(patchCalls[0]).toEqual({
        url: '/api/v1/projects/proj-rename',
        method: 'PATCH',
        body: { name: 'Beta Platform', slug: 'beta-platform' },
      });

      // Header h1, page title event, and stateManager reflect the new name immediately.
      expect(el.shadowRoot?.querySelector('.header h1')?.textContent).toBe(
        'Beta Platform Settings'
      );
      expect(titleEvents[titleEvents.length - 1]).toEqual({
        segments: ['Settings', 'Beta Platform'],
      });
      expect(stateManager.getProject('proj-rename')?.name).toBe('Beta Platform');
      expect(stateManager.getProject('proj-rename')?.slug).toBe('beta-platform');

      // Capabilities must be preserved so Save button remains rendered (and disabled now that input matches).
      const saveBtn = field?.querySelector('sl-button');
      expect(saveBtn).not.toBeNull();
      expect(saveBtn?.hasAttribute('disabled')).toBe(true);
    } finally {
      document.body.removeEventListener(PAGE_TITLE_EVENT, onTitle);
    }
  });

  it('saves on Enter key and omits slug suffix when slug is unchanged', async () => {
    const el = await mount();
    const field = el.shadowRoot?.querySelector('[data-testid="project-name-field"]');
    const input = field?.querySelector('sl-input') as HTMLElement & { value: string };

    input.value = 'alpha project';
    input.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;

    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));

    await vi.waitFor(() => {
      expect(field?.textContent).toContain('Project renamed to alpha project.');
    });
    expect(field?.textContent).not.toContain('(slug:');
    expect(patchCalls[0].body).toEqual({ name: 'alpha project', slug: 'alpha-project' });
  });

  it('prefers _capabilities returned in the PATCH response over stale local ones', async () => {
    patchResponseCapabilities = { actions: ['read'] };
    const el = await mount();
    const field = el.shadowRoot?.querySelector('[data-testid="project-name-field"]');
    const input = field?.querySelector('sl-input') as HTMLElement & { value: string };
    const button = field?.querySelector('sl-button') as HTMLElement;

    input.value = 'Gamma Project';
    input.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;
    button.click();

    await vi.waitFor(() => {
      expect(field?.textContent).toContain(
        'Project renamed to Gamma Project (slug: gamma-project).'
      );
    });
    expect(field?.querySelector('sl-button')).toBeNull();
    expect(input.hasAttribute('disabled')).toBe(true);
  });

  it('shows inline validation error and blocks PATCH for empty or invalid names', async () => {
    const el = await mount();
    const field = el.shadowRoot?.querySelector('[data-testid="project-name-field"]');
    const input = field?.querySelector('sl-input') as HTMLElement & { value: string };
    const button = field?.querySelector('sl-button') as HTMLElement;

    input.value = '   ';
    input.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(button.hasAttribute('disabled')).toBe(true);
    expect(field?.querySelector('[role="alert"]')?.textContent).toContain(
      'Project name cannot be empty.'
    );
    expect(patchCalls).toHaveLength(0);

    input.value = '!!!';
    input.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(button.hasAttribute('disabled')).toBe(true);
    expect(field?.querySelector('[role="alert"]')?.textContent).toContain(
      'Project name must contain at least one letter or digit.'
    );
    expect(patchCalls).toHaveLength(0);
  });

  it('surfaces server-side 400 validation errors cleanly', async () => {
    patchStatus = 400;
    patchResponseBody = {
      error: {
        code: 'validation_error',
        message: 'project slug "global" is reserved for the global project',
      },
    };
    const el = await mount();
    const field = el.shadowRoot?.querySelector('[data-testid="project-name-field"]');
    const input = field?.querySelector('sl-input') as HTMLElement & { value: string };
    const button = field?.querySelector('sl-button') as HTMLElement;

    input.value = 'Global';
    input.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;
    button.click();

    await vi.waitFor(() => {
      expect(field?.querySelector('[role="alert"]')?.textContent).toContain(
        'project slug "global" is reserved for the global project'
      );
    });
    // Header keeps original name since rename failed.
    expect(el.shadowRoot?.querySelector('.header h1')?.textContent).toBe('Alpha Project Settings');
  });

  it('surfaces 409 conflict errors cleanly and preserves current project state', async () => {
    patchStatus = 409;
    patchResponseBody = {
      error: {
        code: 'conflict',
        message: 'A project with slug "existing-project" already exists',
      },
    };
    const el = await mount();
    const field = el.shadowRoot?.querySelector('[data-testid="project-name-field"]');
    const input = field?.querySelector('sl-input') as HTMLElement & { value: string };
    const button = field?.querySelector('sl-button') as HTMLElement;

    input.value = 'Existing Project';
    input.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;
    button.click();

    await vi.waitFor(() => {
      expect(field?.querySelector('[role="alert"]')?.textContent).toContain(
        'A project with slug "existing-project" already exists'
      );
    });
    expect(el.shadowRoot?.querySelector('.header h1')?.textContent).toBe('Alpha Project Settings');
    expect(input.value).toBe('Existing Project');
  });

  it('falls back to a clear conflict message when 409 response has no JSON body', async () => {
    patchStatus = 409;
    patchResponseBody = '';
    const el = await mount();
    const field = el.shadowRoot?.querySelector('[data-testid="project-name-field"]');
    const input = field?.querySelector('sl-input') as HTMLElement & { value: string };
    const button = field?.querySelector('sl-button') as HTMLElement;

    input.value = 'Duplicate Project';
    input.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;
    button.click();

    await vi.waitFor(() => {
      expect(field?.querySelector('[role="alert"]')?.textContent).toContain(
        'A project with this name or slug already exists.'
      );
    });
  });
});
