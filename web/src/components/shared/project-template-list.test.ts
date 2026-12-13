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
 * Tests for project-template-list.ts: "Create Template" and "Create From"
 * both clone a project, so they need hub-scope project.create. Rename and
 * delete are unaffected.
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';

import type { Capabilities } from '../../shared/types.js';
import { resetHubProjectCapabilitiesCache } from '../../client/hub-capabilities.js';
import { PROJECT_TEMPLATE_BUNDLES_FLAG, setFeatureFlag } from '../../utils/feature-flags.js';

const TEMPLATES = [
  {
    id: 't-1',
    name: 'Alpha Template',
    slug: 'alpha-template',
    created: '2026-01-01T00:00:00Z',
    _capabilities: { actions: ['read', 'update'] },
  },
];

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

function createFetchHandler(opts: {
  hubCaps?: Capabilities;
  hubStatus?: number;
  templates?: unknown[];
  projects?: unknown[];
}) {
  return (url: string | URL | Request): Promise<Response> => {
    const path = typeof url === 'string' ? url : url instanceof URL ? url.href : url.url;
    if (path.includes('/api/v1/projects?limit=100')) {
      return Promise.resolve(jsonResponse({ projects: opts.projects ?? [] }));
    }
    if (path.includes('/api/v1/projects?limit=1')) {
      if (opts.hubStatus && opts.hubStatus !== 200) {
        return Promise.resolve(jsonResponse({ error: { code: 'x' } }, opts.hubStatus));
      }
      return Promise.resolve(
        jsonResponse({ projects: [], ...(opts.hubCaps ? { _capabilities: opts.hubCaps } : {}) })
      );
    }
    if (path.includes('/api/v1/projects?isTemplate=true')) {
      return Promise.resolve(jsonResponse({ projects: opts.templates ?? TEMPLATES }));
    }
    return Promise.resolve(jsonResponse({}));
  };
}

async function createComponent(opts: {
  hubCaps?: Capabilities;
  hubStatus?: number;
  templates?: unknown[];
  projects?: unknown[];
  canCloneTemplates?: boolean;
}): Promise<HTMLElement> {
  vi.stubGlobal('fetch', vi.fn(createFetchHandler(opts)));
  const el = document.createElement('scion-project-template-list') as HTMLElement & {
    updateComplete: Promise<boolean>;
    canCloneTemplates: boolean;
  };
  if (opts.canCloneTemplates !== undefined) {
    el.canCloneTemplates = opts.canCloneTemplates;
  }
  document.body.appendChild(el);
  await el.updateComplete;
  await new Promise((resolve) => setTimeout(resolve, 50));
  await el.updateComplete;
  return el;
}

function text(el: HTMLElement, selector: string): string {
  return (el.shadowRoot?.querySelector(selector)?.textContent ?? '').replace(/\s+/g, ' ').trim();
}

function menuItems(el: HTMLElement): string[] {
  return Array.from(el.shadowRoot?.querySelectorAll('.template-row sl-menu-item') ?? []).map(
    (i) => i.textContent?.trim() ?? ''
  );
}

describe('scion-project-template-list — hub project.create gate', () => {
  let element: HTMLElement | null = null;

  beforeAll(async () => {
    await import('./project-template-list.js');
  }, 60_000);

  beforeEach(() => {
    resetHubProjectCapabilitiesCache();
  });

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('shows Create Template and Create From with hub create', async () => {
    element = await createComponent({ hubCaps: { actions: ['list', 'create'] } });

    expect(text(element, '.create-btn')).toContain('Create Template');
    expect(menuItems(element)).toEqual(['Create From', 'Rename', 'Delete']);
  });

  it('hides Create Template and Create From without hub create, keeping rename and delete', async () => {
    element = await createComponent({ hubCaps: { actions: ['list'] } });

    expect(element.shadowRoot?.querySelector('.create-btn')).toBeNull();
    expect(menuItems(element)).toEqual(['Rename', 'Delete']);
    // The template itself is still listed.
    expect(text(element, '.template-name')).toBe('Alpha Template');
  });

  it('fails closed when hub capabilities cannot be loaded', async () => {
    element = await createComponent({ hubStatus: 500 });

    expect(element.shadowRoot?.querySelector('.create-btn')).toBeNull();
    expect(menuItems(element)).not.toContain('Create From');
  });

  it('empty state omits the "create one" hint without hub create', async () => {
    element = await createComponent({ hubCaps: { actions: [] }, templates: [] });

    const empty = text(element, '.empty');
    expect(empty).toContain('No project templates yet.');
    expect(empty).not.toContain('Create one from an existing project.');
  });

  it('empty state keeps the "create one" hint with hub create', async () => {
    element = await createComponent({ hubCaps: { actions: ['create'] }, templates: [] });

    expect(text(element, '.empty')).toContain(
      'No project templates yet. Create one from an existing project.'
    );
  });

  it('hides Create From for a template without project update capability', async () => {
    element = await createComponent({
      hubCaps: { actions: ['list', 'create'] },
      templates: [
        {
          id: 't-ro',
          name: 'Read-Only Template',
          slug: 'read-only-template',
          created: '2026-01-01T00:00:00Z',
          _capabilities: { actions: ['read'] },
        },
      ],
    });

    expect(menuItems(element)).toEqual(['Rename', 'Delete']);
  });

  it('filters Create Template source picker to projects with update capability', async () => {
    element = await createComponent({
      hubCaps: { actions: ['list', 'create'] },
      projects: [
        {
          id: 'p-admin',
          name: 'Admin Project',
          slug: 'admin-project',
          _capabilities: { actions: ['read', 'update'] },
        },
        {
          id: 'p-member',
          name: 'Member Project',
          slug: 'member-project',
          _capabilities: { actions: ['read'] },
        },
        {
          id: 'p-nocaps',
          name: 'No Caps Project',
          slug: 'no-caps-project',
        },
      ],
    });

    const createBtn = element.shadowRoot?.querySelector('.create-btn sl-button') as HTMLElement;
    expect(createBtn).not.toBeNull();
    createBtn.click();
    await (element as HTMLElement & { updateComplete: Promise<boolean> }).updateComplete;
    await new Promise((resolve) => setTimeout(resolve, 50));
    await (element as HTMLElement & { updateComplete: Promise<boolean> }).updateComplete;

    const options = Array.from(element.shadowRoot?.querySelectorAll('sl-dialog sl-option') ?? []);
    expect(options.map((o) => o.getAttribute('value'))).toEqual(['p-admin']);
  });
});

describe('scion-project-template-list — template bundles (Import Template & Export)', () => {
  let element: HTMLElement | null = null;

  beforeAll(async () => {
    await import('./project-template-list.js');
  }, 60_000);

  beforeEach(() => {
    resetHubProjectCapabilitiesCache();
    setFeatureFlag(PROJECT_TEMPLATE_BUNDLES_FLAG, false);
  });

  afterEach(() => {
    element?.remove();
    element = null;
    setFeatureFlag(PROJECT_TEMPLATE_BUNDLES_FLAG, false);
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('hides Import Template and row Export when project.template_bundles experiment is off', async () => {
    setFeatureFlag(PROJECT_TEMPLATE_BUNDLES_FLAG, false);
    element = await createComponent({
      hubCaps: { actions: ['list', 'create', 'clone'] },
      canCloneTemplates: true,
    });

    expect(element.shadowRoot?.querySelector('[data-import-template-btn]')).toBeNull();
    expect(menuItems(element)).not.toContain('Export');
  });

  it('hides Import Template without project.clone even when experiment is on and project.create is granted', async () => {
    setFeatureFlag(PROJECT_TEMPLATE_BUNDLES_FLAG, true);
    element = await createComponent({
      hubCaps: { actions: ['list', 'create'] },
      canCloneTemplates: false,
    });

    expect(element.shadowRoot?.querySelector('[data-import-template-btn]')).toBeNull();
    expect(menuItems(element)).toContain('Export');
  });

  it('hides Import Template without project.create even when experiment is on and canCloneTemplates is true', async () => {
    setFeatureFlag(PROJECT_TEMPLATE_BUNDLES_FLAG, true);
    element = await createComponent({
      hubCaps: { actions: ['list'] },
      canCloneTemplates: true,
    });

    expect(element.shadowRoot?.querySelector('[data-import-template-btn]')).toBeNull();
    expect(menuItems(element)).toContain('Export');
  });

  it('shows Import Template when experiment is on with project.create and project.clone, and opens dialog with asTemplate panel', async () => {
    setFeatureFlag(PROJECT_TEMPLATE_BUNDLES_FLAG, true);
    element = await createComponent({
      hubCaps: { actions: ['list', 'create'] },
      canCloneTemplates: true,
    });

    const importBtn = element.shadowRoot?.querySelector(
      '[data-import-template-btn]'
    ) as HTMLElement | null;
    expect(importBtn).not.toBeNull();
    expect(importBtn?.textContent).toContain('Import Template');

    importBtn!.click();
    await vi.waitFor(() => {
      const panel = element?.shadowRoot?.querySelector('scion-project-import-panel') as
        | (HTMLElement & { asTemplate?: boolean })
        | null;
      expect(panel).not.toBeNull();
      expect(panel?.asTemplate).toBe(true);
    });
  });

  it('hides row Export when template lacks update capability even with experiment on', async () => {
    setFeatureFlag(PROJECT_TEMPLATE_BUNDLES_FLAG, true);
    element = await createComponent({
      hubCaps: { actions: ['list', 'create'] },
      canCloneTemplates: true,
      templates: [
        {
          id: 't-ro',
          name: 'Read-Only Template',
          slug: 'read-only-template',
          created: '2026-01-01T00:00:00Z',
          _capabilities: { actions: ['read'] },
        },
      ],
    });

    expect(menuItems(element)).toEqual(['Rename', 'Delete']);
  });

  it('opens scion-project-export-dialog against the template project when row Export is clicked', async () => {
    setFeatureFlag(PROJECT_TEMPLATE_BUNDLES_FLAG, true);
    element = await createComponent({
      hubCaps: { actions: ['list', 'create'] },
      canCloneTemplates: true,
    });

    const exportItem = element.shadowRoot?.querySelector(
      '[data-export-template-item]'
    ) as HTMLElement | null;
    expect(exportItem).not.toBeNull();
    exportItem!.click();

    await vi.waitFor(() => {
      const dialog = element?.shadowRoot?.querySelector('scion-project-export-dialog') as
        | (HTMLElement & { open?: boolean; projectId?: string; projectName?: string })
        | null;
      expect(dialog).not.toBeNull();
      expect(dialog?.open).toBe(true);
      expect(dialog?.projectId).toBe('t-1');
      expect(dialog?.projectName).toBe('Alpha Template');
    });
  });
});
