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

function json(body: unknown, status = 200): Promise<Response> {
  return Promise.resolve(
    new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    })
  );
}

function parseBody(init?: RequestInit): Record<string, unknown> {
  return JSON.parse(typeof init?.body === 'string' ? init.body : '{}') as Record<string, unknown>;
}

type SettingsEl = HTMLElement & {
  projectId: string;
  updateComplete: Promise<unknown>;
  configDefaultTemplate: string;
  settingsRevision: number | null;
  handleSaveConfig(): Promise<void>;
};

describe('project settings CAS and 409 revision_conflict', () => {
  beforeAll(async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() => json({}))
    );
    await import('./project-settings.js');
  }, 30_000);

  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  async function mount(
    handler: (url: string | URL | Request, init?: RequestInit) => Promise<Response>
  ): Promise<SettingsEl> {
    vi.stubGlobal('fetch', vi.fn(handler));
    const el = document.createElement('scion-page-project-settings') as SettingsEl;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('.config-actions')).not.toBeNull();
    });
    await el.updateComplete;
    return el;
  }

  function baseProjectResponse(path: string): Promise<Response> | null {
    if (path.match(/\/api\/v1\/projects\/[^/?]+($|\?)/)) {
      return json({
        id: 'proj-1',
        name: 'Test Project',
        slug: 'test-project',
        _capabilities: { actions: ['update', 'manage'] },
      });
    }
    if (path.includes('/templates')) {
      return json({ templates: [], page: 1, pageSize: 100, total: 0 });
    }
    return null;
  }

  it('captures revision from /settings/resolved, sends expected_revision on PUT, and advances revision on save', async () => {
    const putBodies: Array<Record<string, unknown>> = [];
    let serverRevision = 2;

    const el = await mount((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      const method = (init?.method ?? 'GET').toUpperCase();
      const base = baseProjectResponse(path);
      if (base) return base;
      if (path.includes('/settings/resolved')) {
        return json({
          project: { defaultTemplate: 'tmpl-a' },
          settings: {},
          revision: serverRevision,
        });
      }
      if (path.endsWith('/settings') && method === 'PUT') {
        const body = parseBody(init);
        putBodies.push(body);
        serverRevision += 1;
        return json({ defaultTemplate: body.defaultTemplate, revision: serverRevision });
      }
      return json({});
    });

    expect(el.settingsRevision).toBe(2);

    el.configDefaultTemplate = 'tmpl-b';
    await el.handleSaveConfig();
    await el.updateComplete;

    expect(putBodies[0]?.expected_revision).toBe(2);
    expect(el.settingsRevision).toBe(3);

    el.configDefaultTemplate = 'tmpl-c';
    await el.handleSaveConfig();
    await el.updateComplete;

    expect(putBodies[1]?.expected_revision).toBe(3);
    expect(el.settingsRevision).toBe(4);
  });

  it('captures revision from fallback GET /settings when /settings/resolved returns 404', async () => {
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    const putBodies: Array<Record<string, unknown>> = [];

    const el = await mount((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      const method = (init?.method ?? 'GET').toUpperCase();
      const base = baseProjectResponse(path);
      if (base) return base;
      if (path.includes('/settings/resolved')) {
        return json({ error: { code: 'not_found', message: 'not found' } }, 404);
      }
      if (path.endsWith('/settings') && method === 'GET') {
        return json({ defaultTemplate: 'tmpl-a', revision: 7 });
      }
      if (path.endsWith('/settings') && method === 'PUT') {
        const body = parseBody(init);
        putBodies.push(body);
        return json({ defaultTemplate: body.defaultTemplate, revision: 8 });
      }
      return json({});
    });

    expect(el.settingsRevision).toBe(7);

    el.configDefaultTemplate = 'tmpl-b';
    await el.handleSaveConfig();
    await el.updateComplete;

    expect(putBodies[0]?.expected_revision).toBe(7);
    expect(el.settingsRevision).toBe(8);
  });

  it('surfaces 409 revision_conflict with reload banner and reloads settings cleanly', async () => {
    const putBodies: Array<Record<string, unknown>> = [];
    let serverRevision = 5;
    let serverTemplate = 'tmpl-initial';

    const el = await mount((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      const method = (init?.method ?? 'GET').toUpperCase();
      const base = baseProjectResponse(path);
      if (base) return base;
      if (path.includes('/settings/resolved')) {
        return json({
          project: { defaultTemplate: serverTemplate },
          settings: {},
          revision: serverRevision,
        });
      }
      if (path.endsWith('/settings') && method === 'PUT') {
        const body = parseBody(init);
        putBodies.push(body);
        if (body.expected_revision !== serverRevision) {
          return json(
            {
              error: {
                code: 'revision_conflict',
                message: 'Project settings changed concurrently; reload and save again.',
                details: {
                  conflicted: [
                    {
                      section: 'project_settings',
                      expected_revision: body.expected_revision,
                      current_revision: serverRevision,
                    },
                  ],
                },
              },
            },
            409
          );
        }
        serverRevision += 1;
        serverTemplate = typeof body.defaultTemplate === 'string' ? body.defaultTemplate : '';
        return json({ defaultTemplate: serverTemplate, revision: serverRevision });
      }
      return json({});
    });

    // Simulate concurrent edit by another user.
    serverRevision = 6;
    serverTemplate = 'tmpl-remote';

    el.configDefaultTemplate = 'tmpl-local';
    await el.handleSaveConfig();
    await el.updateComplete;

    expect(putBodies[0]?.expected_revision).toBe(5);
    const banner = el.shadowRoot!.querySelector('[data-conflict-banner="project_settings"]');
    expect(banner).not.toBeNull();
    expect(banner!.textContent).toContain(
      'Project settings have been changed since you loaded this page'
    );
    expect(el.shadowRoot!.querySelector('.config-status.error')).toBeNull();

    const reloadBtn = banner!.querySelector('sl-button') as HTMLElement;
    expect(reloadBtn).not.toBeNull();
    reloadBtn.click();

    await vi.waitFor(() => {
      expect(el.settingsRevision).toBe(6);
      expect(el.shadowRoot!.querySelector('[data-conflict-banner="project_settings"]')).toBeNull();
    });
    expect(el.configDefaultTemplate).toBe('tmpl-remote');

    el.configDefaultTemplate = 'tmpl-merged';
    await el.handleSaveConfig();
    await el.updateComplete;

    expect(putBodies[1]?.expected_revision).toBe(6);
    expect(el.settingsRevision).toBe(7);
  });

  it('omits expected_revision when GET omits revision (older hub)', async () => {
    const putBodies: Array<Record<string, unknown>> = [];

    const el = await mount((url, init) => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      const method = (init?.method ?? 'GET').toUpperCase();
      const base = baseProjectResponse(path);
      if (base) return base;
      if (path.includes('/settings/resolved')) {
        return json({ project: { defaultTemplate: 'tmpl-a' }, settings: {} });
      }
      if (path.endsWith('/settings') && method === 'PUT') {
        const body = parseBody(init);
        putBodies.push(body);
        return json({ defaultTemplate: body.defaultTemplate });
      }
      return json({});
    });

    expect(el.settingsRevision).toBeNull();

    el.configDefaultTemplate = 'tmpl-b';
    await el.handleSaveConfig();
    await el.updateComplete;

    expect(putBodies[0]).not.toHaveProperty('expected_revision');
  });
});
