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

import { describe, it, expect, beforeAll, afterEach, vi } from 'vitest';

type ConfigHost = HTMLElement & {
  updateComplete: Promise<unknown>;
  loadProjectDefaults(): Promise<void>;
  saveScratchpadDefault(enabled: boolean): Promise<void>;
  loading: boolean;
  activeTab: string;
  scratchpadEnabled: boolean;
  scratchpadApiAvailable: boolean;
  projectDefaultsRevision: number | null;
};

function jsonResponse(body: unknown, status = 200): Promise<Response> {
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

describe('admin server config project-defaults CAS', () => {
  beforeAll(async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() => jsonResponse({}))
    );
    await import('./admin-server-config.js');
  }, 30_000);

  afterEach(() => {
    document.body.innerHTML = '';
    vi.restoreAllMocks();
  });

  async function mount(
    fetchImpl: (input: string | URL | Request, init?: RequestInit) => Promise<Response>
  ): Promise<ConfigHost> {
    vi.stubGlobal('fetch', vi.fn(fetchImpl));
    const el = document.createElement('scion-page-admin-server-config') as ConfigHost;
    document.body.appendChild(el);
    el.loading = false;
    el.activeTab = 'agents';
    await el.loadProjectDefaults();
    await el.updateComplete;
    return el;
  }

  it('captures revision from GET (including 0), sends expected_revision on PUT, and advances revision on save', async () => {
    const putBodies: Array<Record<string, unknown>> = [];
    let currentRevision = 0;

    const el = await mount((input, init) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.pathname : input.url;
      const method = (init?.method ?? 'GET').toUpperCase();
      if (url.includes('/api/v1/admin/project-defaults') && method === 'GET') {
        return jsonResponse({ default_scratchpad: true, revision: currentRevision });
      }
      if (url.includes('/api/v1/admin/project-defaults') && method === 'PUT') {
        const body = parseBody(init);
        putBodies.push(body);
        currentRevision += 1;
        return jsonResponse({
          default_scratchpad: body.default_scratchpad,
          revision: currentRevision,
        });
      }
      return jsonResponse({});
    });

    expect(el.scratchpadEnabled).toBe(true);
    expect(el.projectDefaultsRevision).toBe(0);

    await el.saveScratchpadDefault(false);
    await el.updateComplete;

    expect(putBodies[0]).toEqual({ default_scratchpad: false, expected_revision: 0 });
    expect(el.scratchpadEnabled).toBe(false);
    expect(el.projectDefaultsRevision).toBe(1);

    await el.saveScratchpadDefault(true);
    await el.updateComplete;

    expect(putBodies[1]).toEqual({ default_scratchpad: true, expected_revision: 1 });
    expect(el.scratchpadEnabled).toBe(true);
    expect(el.projectDefaultsRevision).toBe(2);
  });

  it('surfaces 409 revision_conflict with reload guidance, reverts toggle, and reloads cleanly', async () => {
    const putBodies: Array<Record<string, unknown>> = [];
    let serverScratchpad = true;
    let serverRevision = 3;

    const el = await mount((input, init) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.pathname : input.url;
      const method = (init?.method ?? 'GET').toUpperCase();
      if (url.includes('/api/v1/admin/project-defaults') && method === 'GET') {
        return jsonResponse({ default_scratchpad: serverScratchpad, revision: serverRevision });
      }
      if (url.includes('/api/v1/admin/project-defaults') && method === 'PUT') {
        const body = parseBody(init);
        putBodies.push(body);
        if (body.expected_revision !== serverRevision) {
          return jsonResponse(
            {
              error: {
                code: 'revision_conflict',
                message: 'Project defaults changed concurrently; reload and save again.',
                details: {
                  conflicted: [
                    {
                      section: 'project_defaults',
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
        serverScratchpad = Boolean(body.default_scratchpad);
        return jsonResponse({ default_scratchpad: serverScratchpad, revision: serverRevision });
      }
      return jsonResponse({});
    });

    // Another admin updates project defaults concurrently before our save.
    serverScratchpad = false;
    serverRevision = 4;

    await el.saveScratchpadDefault(false);
    await el.updateComplete;

    expect(putBodies[0]).toEqual({ default_scratchpad: false, expected_revision: 3 });
    expect(el.scratchpadEnabled).toBe(true);

    const banner = el.shadowRoot!.querySelector('[data-conflict-banner="project_defaults"]');
    expect(banner).not.toBeNull();
    expect(banner!.textContent).toContain(
      'Project defaults have been changed since you loaded this page'
    );
    expect(banner!.textContent).toContain('project_defaults');

    const reloadBtn = banner!.querySelector('sl-button') as HTMLElement;
    expect(reloadBtn).not.toBeNull();
    reloadBtn.click();

    await vi.waitFor(() => {
      expect(el.projectDefaultsRevision).toBe(4);
      expect(el.shadowRoot!.querySelector('[data-conflict-banner="project_defaults"]')).toBeNull();
    });
    expect(el.scratchpadEnabled).toBe(false);

    await el.saveScratchpadDefault(true);
    await el.updateComplete;
    expect(putBodies[1]).toEqual({ default_scratchpad: true, expected_revision: 4 });
    expect(el.projectDefaultsRevision).toBe(5);
  });

  it('omits expected_revision when GET omits revision (older hub)', async () => {
    const putBodies: Array<Record<string, unknown>> = [];

    const el = await mount((input, init) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.pathname : input.url;
      const method = (init?.method ?? 'GET').toUpperCase();
      if (url.includes('/api/v1/admin/project-defaults') && method === 'GET') {
        return jsonResponse({ default_scratchpad: true });
      }
      if (url.includes('/api/v1/admin/project-defaults') && method === 'PUT') {
        const body = parseBody(init);
        putBodies.push(body);
        return jsonResponse({ default_scratchpad: body.default_scratchpad });
      }
      return jsonResponse({});
    });

    await el.saveScratchpadDefault(false);
    await el.updateComplete;

    expect(putBodies[0]).toEqual({ default_scratchpad: false });
    expect(putBodies[0]).not.toHaveProperty('expected_revision');
  });

  it('reverts toggle and displays an error message on non-conflict PUT failure', async () => {
    const el = await mount((input, init) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.pathname : input.url;
      const method = (init?.method ?? 'GET').toUpperCase();
      if (url.includes('/api/v1/admin/project-defaults') && method === 'GET') {
        return jsonResponse({ default_scratchpad: true, revision: 2 });
      }
      if (url.includes('/api/v1/admin/project-defaults') && method === 'PUT') {
        return jsonResponse({ error: { code: 'internal_error', message: 'db offline' } }, 500);
      }
      return jsonResponse({});
    });

    await el.saveScratchpadDefault(false);
    await el.updateComplete;

    expect(el.scratchpadEnabled).toBe(true);
    const section = el.shadowRoot!.querySelector('[data-section="project_defaults"]');
    expect(section!.textContent).toContain('db offline');
  });
});
