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

import { describe, it, expect, beforeAll, beforeEach, afterEach, vi } from 'vitest';
import { DESKTOPS_FLAG, setFeatureFlag } from '../../utils/feature-flags.js';
import { clearAdminStatus } from '../../client/admin-status.js';
import type { ScionPageProjectDesktops } from './project-desktops.js';

vi.mock('../../utils/toast.js', () => ({
  showToast: vi.fn(),
}));

describe('scion-page-project-desktops', () => {
  beforeAll(async () => {
    await import('./project-desktops.js');
  });

  beforeEach(() => {
    vi.restoreAllMocks();
    setFeatureFlag(DESKTOPS_FLAG, false);
  });

  afterEach(() => {
    document.body.innerHTML = '';
    setFeatureFlag(DESKTOPS_FLAG, false);
  });

  it('renders 404 and makes zero API calls when hub.desktops is off', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch');
    const el = document.createElement('scion-page-project-desktops') as ScionPageProjectDesktops;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('scion-page-404')).not.toBeNull();
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('lists project desktops without thumbnails when hub.desktops is on', async () => {
    setFeatureFlag(DESKTOPS_FLAG, true);
    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/api/v1/projects/proj-1/desktops')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              desktops: [
                {
                  id: 'desk-1',
                  project_id: 'proj-1',
                  name: 'Linux QA Box',
                  status: 'paused',
                  control_state: 'paused',
                  session_generation: 1,
                  control_generation: 1,
                  control_paused: true,
                  frame_ready: true,
                  gray_screen_detected: false,
                  viewer_count: 1,
                  stream_path: '/api/v1/desktops/desk-1/stream',
                  participants: [
                    { principal_id: 'user-a', principal_kind: 'human', role: 'owner' },
                  ],
                },
              ],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(
        new Response(JSON.stringify({ id: 'proj-1', name: 'Demo Project' }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      );
    });

    const el = document.createElement('scion-page-project-desktops') as ScionPageProjectDesktops;
    el.projectId = 'proj-1';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-testid="desktop-row"]').length).toBe(1);
    });

    const row = el.shadowRoot?.querySelector('[data-testid="desktop-row"]');
    expect(row?.textContent).toContain('Linux QA Box');
    expect(row?.textContent).toContain('Control paused');
    // No thumbnails in list by default.
    expect(row?.querySelector('img, canvas')).toBeNull();
  });

  it('surfaces 403 ineligible-project error cleanly', async () => {
    setFeatureFlag(DESKTOPS_FLAG, true);
    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/api/v1/projects/proj-ineligible/desktops')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              error: {
                code: 'project_desktops_not_eligible',
                message: 'project is not eligible for desktops',
              },
            }),
            { status: 403, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(
        new Response(JSON.stringify({ id: 'proj-ineligible' }), { status: 200 })
      );
    });

    const el = document.createElement('scion-page-project-desktops') as ScionPageProjectDesktops;
    el.projectId = 'proj-ineligible';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="desktops-error-banner"]')).not.toBeNull();
    });
    const banner = el.shadowRoot?.querySelector('[data-testid="desktops-error-banner"]');
    expect(banner?.textContent).toContain('Project is not eligible for Desktops');
  });
});

describe('scion-page-project-desktops Delete visibility', () => {
  beforeAll(async () => {
    await import('./project-desktops.js');
  });

  beforeEach(() => {
    vi.restoreAllMocks();
    clearAdminStatus();
    setFeatureFlag(DESKTOPS_FLAG, true);
  });

  afterEach(() => {
    document.body.innerHTML = '';
    clearAdminStatus();
    setFeatureFlag(DESKTOPS_FLAG, false);
  });

  async function mount(
    userId: string | null,
    opts: { isAdmin?: boolean; adminStatusFails?: boolean } = {}
  ): Promise<ScionPageProjectDesktops> {
    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.includes('/auth/admin-status')) {
        if (opts.adminStatusFails) return Promise.resolve(new Response('{}', { status: 500 }));
        return Promise.resolve(
          new Response(
            JSON.stringify({
              isAdmin: opts.isAdmin === true,
              isSuperAdmin: false,
              permissions: [],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (url.includes('/api/v1/projects/proj-1/desktops')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              desktops: [
                {
                  id: 'desk-1',
                  project_id: 'proj-1',
                  name: 'Shared Desktop',
                  status: 'paused',
                  control_state: 'paused',
                  session_generation: 1,
                  control_generation: 1,
                  control_paused: true,
                  frame_ready: true,
                  gray_screen_detected: false,
                  viewer_count: 1,
                  stream_path: '/api/v1/desktops/desk-1/stream',
                  participants: [
                    { principal_id: 'owner-1', principal_kind: 'human', role: 'owner' },
                    { principal_id: 'op-1', principal_kind: 'human', role: 'operator' },
                    { principal_id: 'viewer-1', principal_kind: 'human', role: 'viewer' },
                  ],
                },
              ],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      return Promise.resolve(
        new Response(JSON.stringify({ id: 'proj-1', name: 'Demo Project' }), { status: 200 })
      );
    });
    const el = document.createElement('scion-page-project-desktops') as ScionPageProjectDesktops;
    el.projectId = 'proj-1';
    el.pageData = {
      path: '/projects/proj-1/desktops',
      title: 'Desktops',
      ...(userId ? { user: { id: userId, email: 'u@example.com', name: 'U' } } : {}),
    };
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelectorAll('[data-testid="desktop-row"]').length).toBe(1);
    });
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;
    return el;
  }

  const deleteBtn = (el: ScionPageProjectDesktops): Element | null | undefined =>
    el.shadowRoot?.querySelector('[data-testid="desktop-row-delete"]');

  it('shows Delete to the desktop owner', async () => {
    expect(deleteBtn(await mount('owner-1'))).not.toBeNull();
  });

  it('shows Delete to a hub admin who is only a viewer participant', async () => {
    expect(deleteBtn(await mount('viewer-1', { isAdmin: true }))).not.toBeNull();
  });

  it('hides Delete from an ordinary viewer', async () => {
    expect(deleteBtn(await mount('viewer-1'))).toBeNull();
  });

  it('hides Delete from an operator', async () => {
    expect(deleteBtn(await mount('op-1'))).toBeNull();
  });

  it('hides Delete when the user is unknown or admin status cannot be loaded', async () => {
    expect(deleteBtn(await mount(null))).toBeNull();
    document.body.innerHTML = '';
    clearAdminStatus();
    expect(deleteBtn(await mount('viewer-1', { adminStatusFails: true }))).toBeNull();
  });
});

describe('scion-page-project-desktops create request IDs', () => {
  type CreateInternals = {
    openCreateDialog(): void;
    handleCreateSubmit(e: Event): Promise<void>;
    desktops: unknown[];
    createName: string;
    createError: { code: string } | null;
    createDialogOpen: boolean;
  };

  const createdBody = (name: string): string =>
    JSON.stringify({
      id: `desk-${name}`,
      project_id: 'proj-1',
      name,
      status: 'running',
      control_state: 'paused',
      session_generation: 1,
      control_generation: 1,
      control_paused: true,
      participants: [],
    });

  const truncated = (status: number): Response =>
    new Response(
      new ReadableStream({
        start(controller) {
          controller.error(new Error('connection reset mid-body'));
        },
      }),
      { status, headers: { 'Content-Type': 'application/json' } }
    );

  beforeAll(async () => {
    await import('./project-desktops.js');
  });

  beforeEach(() => {
    vi.restoreAllMocks();
    setFeatureFlag(DESKTOPS_FLAG, true);
  });

  afterEach(() => {
    document.body.innerHTML = '';
    setFeatureFlag(DESKTOPS_FLAG, false);
  });

  /** Mounts the page with POST responses taken, in order, from `posts`. */
  async function mount(posts: Array<() => Response>): Promise<{
    el: CreateInternals;
    requestIds: string[];
    bodies: Array<Record<string, unknown>>;
  }> {
    const requestIds: string[] = [];
    const bodies: Array<Record<string, unknown>> = [];
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (init?.method === 'POST' && url.endsWith('/api/v1/projects/proj-1/desktops')) {
        const body = JSON.parse(typeof init.body === 'string' ? init.body : '{}') as Record<
          string,
          unknown
        >;
        bodies.push(body);
        requestIds.push(body.request_id as string);
        const next = posts.shift();
        if (!next) throw new Error('unexpected extra create POST');
        return Promise.resolve(next());
      }
      if (url.includes('/api/v1/projects/proj-1/desktops')) {
        return Promise.resolve(
          new Response(JSON.stringify({ desktops: [] }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(
        new Response(JSON.stringify({ id: 'proj-1', name: 'Demo' }), { status: 200 })
      );
    });
    const page = document.createElement('scion-page-project-desktops') as ScionPageProjectDesktops;
    page.projectId = 'proj-1';
    document.body.appendChild(page);
    await page.updateComplete;
    const el = page as unknown as CreateInternals;
    el.openCreateDialog();
    el.createName = 'QA Box';
    return { el, requestIds, bodies };
  }

  const submit = (el: CreateInternals): Promise<void> => el.handleCreateSubmit(new Event('submit'));

  it('a truncated 201 body keeps the request ID so the same-dialog retry resumes one create', async () => {
    const { el, requestIds } = await mount([
      () => truncated(201),
      () => new Response(createdBody('QA Box'), { status: 200 }),
    ]);

    await submit(el);
    expect(el.createError?.code).toBe('response_unreadable');
    expect(el.createDialogOpen).toBe(true);

    await submit(el);
    expect(requestIds).toHaveLength(2);
    expect(requestIds[1]).toBe(requestIds[0]);
    expect(el.createError).toBeNull();
    expect(el.createDialogOpen).toBe(false);
  });

  it('keeps the request ID for a 2xx body that is not an authoritative desktop and for ambiguous 5xx', async () => {
    const { el, requestIds } = await mount([
      () => new Response(JSON.stringify({ ok: true }), { status: 201 }),
      () => new Response(JSON.stringify({ error: { code: 'x', message: 'y' } }), { status: 503 }),
      () => new Response(createdBody('QA Box'), { status: 201 }),
    ]);

    await submit(el);
    expect(el.createError?.code).toBe('response_invalid');
    await submit(el);
    await submit(el);
    expect(new Set(requestIds).size).toBe(1);
    expect(requestIds).toHaveLength(3);
  });

  it('keeps the request ID for uncertain 4xx (408 timeout, 429 rate limit)', async () => {
    const { el, requestIds } = await mount([
      () => new Response('', { status: 408 }),
      () => new Response('', { status: 429 }),
      () => new Response(createdBody('QA Box'), { status: 201 }),
    ]);

    await submit(el);
    await submit(el);
    await submit(el);
    expect(requestIds).toHaveLength(3);
    expect(new Set(requestIds).size).toBe(1);
  });

  it('keeps the request ID through 401/403/404 after an uncertain commit and exposes no result while denied', async () => {
    const { el, requestIds } = await mount([
      () => truncated(201),
      () =>
        new Response(JSON.stringify({ error: { code: 'unauthorized', message: 'expired' } }), {
          status: 401,
        }),
      () =>
        new Response(JSON.stringify({ error: { code: 'forbidden', message: 'denied' } }), {
          status: 403,
        }),
      () => new Response('<html>not found</html>', { status: 404 }),
      () => new Response(createdBody('QA Box'), { status: 200 }),
    ]);

    await submit(el);
    for (let i = 0; i < 3; i++) {
      await submit(el);
      expect(el.createDialogOpen).toBe(true);
      expect(el.desktops).toHaveLength(0);
    }
    await submit(el);
    expect(requestIds).toHaveLength(5);
    expect(new Set(requestIds).size).toBe(1);
    expect(el.createDialogOpen).toBe(false);
    expect(el.desktops).toHaveLength(1);
  });

  it('a foreign structured 409/410/422 from an intermediary after an uncertain commit keeps the request ID', async () => {
    const foreign =
      (status: number, code: string): (() => Response) =>
      () =>
        new Response(JSON.stringify({ error: { code, message: 'x' } }), { status });
    const { el, requestIds } = await mount([
      () => truncated(201),
      foreign(409, 'proxy_conflict'),
      foreign(410, 'upstream_gone'),
      foreign(422, 'upstream_unprocessable'),
      () => new Response(createdBody('QA Box'), { status: 201 }),
    ]);

    for (let i = 0; i < 5; i++) await submit(el);
    expect(requestIds).toHaveLength(5);
    expect(new Set(requestIds).size).toBe(1);
  });

  it.each([
    [409, 'request_id_conflict'],
    [410, 'desktop_deleted'],
    [409, 'desktop_capacity_exhausted'],
    [409, 'desktop_budget_exhausted'],
    [502, 'broker_create_failed'],
    [422, 'desktop_isolated_provider_required'],
    [422, 'desktop_source_unverified'],
    [403, 'project_binding_mismatch'],
  ])(
    'an authoritative Hub refusal %i %s after an uncertain commit resets the request ID',
    async (status, code) => {
      const { el, requestIds } = await mount([
        () => truncated(201),
        () => new Response(JSON.stringify({ error: { code, message: 'x' } }), { status }),
        () => new Response(createdBody('QA Box'), { status: 201 }),
      ]);

      await submit(el);
      await submit(el);
      await submit(el);
      expect(requestIds[1]).toBe(requestIds[0]);
      expect(requestIds[2]).not.toBe(requestIds[0]);
    }
  );

  it('a definitive 4xx refusal gives the next attempt with the same payload a fresh request ID', async () => {
    const { el, requestIds } = await mount([
      () =>
        new Response(
          JSON.stringify({ error: { code: 'desktop_capacity_exhausted', message: 'full' } }),
          {
            status: 409,
          }
        ),
      () => new Response(createdBody('QA Box'), { status: 201 }),
    ]);

    await submit(el);
    await submit(el);
    expect(requestIds).toHaveLength(2);
    expect(requestIds[1]).not.toBe(requestIds[0]);
  });

  it('a fresh deliberate create after a validated success gets a new request ID, even with the same name', async () => {
    const { el, requestIds } = await mount([
      () => new Response(createdBody('QA Box'), { status: 201 }),
      () => new Response(createdBody('QA Box'), { status: 201 }),
    ]);

    await submit(el);
    expect(el.createDialogOpen).toBe(false);

    el.openCreateDialog();
    el.createName = 'QA Box';
    await submit(el);
    expect(requestIds).toHaveLength(2);
    expect(requestIds[1]).not.toBe(requestIds[0]);
  });

  it('after an uncertain result, an edited name is ignored: the retry resends the original payload and request ID', async () => {
    const { el, requestIds, bodies } = await mount([
      () => truncated(201),
      () => new Response(createdBody('QA Box'), { status: 201 }),
    ]);
    (el as unknown as { createBrokerId: string }).createBrokerId = 'broker-a';

    await submit(el);
    el.createName = 'Other';
    (el as unknown as { createBrokerId: string }).createBrokerId = 'broker-b';
    await submit(el);

    expect(requestIds).toHaveLength(2);
    expect(bodies[0]).toEqual({ name: 'QA Box', broker_id: 'broker-a', request_id: requestIds[0] });
    expect(bodies[1]).toEqual({ name: 'QA Box', broker_id: 'broker-a', request_id: requestIds[0] });
    // The validated success still resets the form.
    expect(el.createDialogOpen).toBe(false);
    expect(el.createName).toBe('');
    expect(el.createError).toBeNull();
  });
});
