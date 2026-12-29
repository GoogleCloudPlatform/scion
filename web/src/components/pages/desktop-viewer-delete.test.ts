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
 * Desktop viewer: every Delete outcome. Responses use the shapes
 * pkg/hub/desktops deleteDesktop writes.
 */

import { describe, it, expect, beforeAll, beforeEach, afterEach, vi } from 'vitest';
import { DESKTOPS_FLAG, setFeatureFlag } from '../../utils/feature-flags.js';
import { clearAdminStatus } from '../../client/admin-status.js';
import { showToast } from '../../utils/toast.js';
import { navigateTo } from '../../client/navigation.js';
import type { ScionPageDesktopViewer } from './desktop-viewer.js';

vi.mock('../../utils/toast.js', () => ({
  showToast: vi.fn(),
}));

vi.mock('../../client/navigation.js', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../client/navigation.js')>();
  return { ...actual, navigateTo: vi.fn() };
});

type Responder = () => Response | Promise<Response>;

const json = (status: number, body: unknown): Response =>
  new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });

const hubError =
  (status: number, code: string): Responder =>
  () =>
    json(status, { error: { code, message: 'raw hub detail' } });

const deleteReply =
  (body: Record<string, unknown>): Responder =>
  () =>
    json(200, body);

const DESKTOP = {
  id: 'desk-1',
  project_id: 'proj-1',
  name: 'Secret Desktop',
  status: 'paused',
  control_state: 'paused',
  session_generation: 1,
  control_generation: 1,
  control_paused: true,
  frame_ready: false,
  gray_screen_detected: false,
  viewer_count: 1,
  stream_path: '/api/v1/desktops/desk-1/stream',
  participants: [
    { principal_id: 'owner-1', principal_kind: 'human', role: 'owner' },
    { principal_id: 'viewer-1', principal_kind: 'human', role: 'viewer' },
  ],
};

interface Harness {
  el: ScionPageDesktopViewer;
  deleteUrls: string[];
}

async function mount(deletes: Responder[]): Promise<Harness> {
  const queue = [...deletes];
  const deleteUrls: string[] = [];
  vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
    const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
    if (url.includes('/auth/admin-status')) {
      return json(200, { isAdmin: false, isSuperAdmin: false, permissions: [] });
    }
    if (init?.method === 'DELETE' && url.endsWith('/api/v1/desktops/desk-1')) {
      deleteUrls.push(url);
      const next = queue.shift();
      if (!next) throw new Error('unexpected extra DELETE');
      return next();
    }
    if (url.includes('/api/v1/desktops/desk-1')) {
      return json(200, DESKTOP);
    }
    return json(200, { id: 'proj-1', name: 'Demo' });
  });
  const el = document.createElement('scion-page-desktop-viewer') as ScionPageDesktopViewer;
  el.projectId = 'proj-1';
  el.desktopId = 'desk-1';
  el.pageData = {
    path: '/projects/proj-1/desktops/desk-1',
    title: 'Desktop',
    user: { id: 'owner-1', email: 'owner@example.com', name: 'Owner' },
  };
  document.body.appendChild(el);
  await vi.waitFor(() => {
    expect(el.shadowRoot?.querySelector('[data-testid="desktop-delete-btn"]')).not.toBeNull();
  });
  return { el, deleteUrls };
}

const q = (el: Element, testId: string): Element | null | undefined =>
  el.shadowRoot?.querySelector(`[data-testid="${testId}"]`);

async function clickDelete(el: ScionPageDesktopViewer, calls: string[], n: number): Promise<void> {
  (q(el, 'desktop-delete-btn') as HTMLElement).click();
  await vi.waitFor(() => expect(calls).toHaveLength(n));
  // Let the outcome settle and render.
  await new Promise((r) => setTimeout(r, 0));
  await el.updateComplete;
}

const toastMessages = (): string[] => vi.mocked(showToast).mock.calls.map((c) => String(c[0]));

describe('desktop viewer Delete outcomes', () => {
  beforeAll(async () => {
    await import('./desktop-viewer.js');
  });

  beforeEach(() => {
    vi.restoreAllMocks();
    vi.mocked(showToast).mockClear();
    vi.mocked(navigateTo).mockClear();
    clearAdminStatus();
    setFeatureFlag(DESKTOPS_FLAG, true);
    class IdleWS {
      static readonly OPEN = 1;
      readyState = 0;
      binaryType = 'arraybuffer';
      close(): void {
        this.readyState = 3;
      }
      send(): void {}
    }
    vi.stubGlobal('WebSocket', IdleWS);
  });

  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
    clearAdminStatus();
    setFeatureFlag(DESKTOPS_FLAG, false);
  });

  it('a validated delete announces removal, makes no capacity claim and returns to the list', async () => {
    const { el, deleteUrls } = await mount([
      deleteReply({
        id: 'desk-1',
        status: 'deleted',
        capacity_released: true,
        already_deleted: false,
      }),
    ]);
    await clickDelete(el, deleteUrls, 1);
    expect(toastMessages()).toEqual(['Deleted desktop "Secret Desktop".']);
    expect(toastMessages().join(' ')).not.toMatch(/capacity|released|freed/i);
    expect(navigateTo).toHaveBeenCalledWith('/projects/proj-1/desktops');
  });

  it('an already-completed delete is announced as already deleted', async () => {
    const { el, deleteUrls } = await mount([
      deleteReply({
        id: 'desk-1',
        status: 'deleted',
        capacity_released: false,
        already_deleted: true,
      }),
    ]);
    await clickDelete(el, deleteUrls, 1);
    expect(toastMessages()).toEqual(['Desktop "Secret Desktop" was already deleted.']);
    expect(navigateTo).toHaveBeenCalledWith('/projects/proj-1/desktops');
  });

  it.each([
    ['404 not_found', hubError(404, 'not_found'), 'Deletion could not be confirmed'],
    [
      '410 with no body',
      (): Response => new Response('', { status: 410 }),
      'Deletion could not be confirmed',
    ],
    ['403 owner_required', hubError(403, 'owner_required'), 'You no longer have access'],
    ['401', hubError(401, 'unauthorized'), 'You no longer have access'],
  ])(
    '%s masks the session immediately, never claims deletion and offers no retry',
    async (_label, reply, phrase) => {
      const { el, deleteUrls } = await mount([reply]);
      await clickDelete(el, deleteUrls, 1);
      const root = el.shadowRoot;
      const err = q(el, 'desktop-viewer-error')?.textContent ?? '';
      expect(err).toContain(phrase);
      // Masked: no picture, no input surface, no name, no Delete/Retry.
      expect(root?.querySelector('canvas')).toBeNull();
      expect(root?.textContent).not.toContain('Secret Desktop');
      expect(q(el, 'desktop-delete-btn')).toBeNull();
      expect(toastMessages()).toEqual([]);
      expect(navigateTo).not.toHaveBeenCalled();
    }
  );

  it.each([
    [
      'mismatched success',
      deleteReply({
        id: 'desk-2',
        status: 'deleted',
        capacity_released: true,
        already_deleted: false,
      }),
      'could not be verified',
    ],
    [
      'malformed success',
      (): Response => new Response('{"id":', { status: 200 }),
      'could not be verified',
    ],
    [
      'lost reply',
      (): Response => {
        throw new TypeError('Failed to fetch');
      },
      'was lost',
    ],
    ['pending cleanup', hubError(503, 'broker_teardown_failed'), 'cleanup is still pending'],
    [
      'unconfirmed absence',
      hubError(503, 'broker_absence_unconfirmed'),
      'cleanup is still pending',
    ],
  ])(
    '%s keeps the desktop with an explicit Retry Delete and claims nothing',
    async (_label, reply, phrase) => {
      const { el, deleteUrls } = await mount([reply]);
      await clickDelete(el, deleteUrls, 1);
      const banner = q(el, 'desktop-action-error')?.textContent ?? '';
      expect(banner).toContain(phrase);
      expect(banner).not.toMatch(/capacity|released|freed/i);
      expect(q(el, 'desktop-delete-btn')?.textContent?.trim()).toBe('Retry Delete');
      expect(toastMessages()).toEqual([]);
      expect(navigateTo).not.toHaveBeenCalled();
    }
  );

  it('Retry Delete after pending cleanup targets the same desktop and finishes on a validated reply', async () => {
    const { el, deleteUrls } = await mount([
      hubError(503, 'broker_teardown_failed'),
      deleteReply({
        id: 'desk-1',
        status: 'deleted',
        capacity_released: false,
        already_deleted: false,
      }),
    ]);
    await clickDelete(el, deleteUrls, 1);
    await clickDelete(el, deleteUrls, 2);
    expect(deleteUrls).toEqual(['/api/v1/desktops/desk-1', '/api/v1/desktops/desk-1']);
    expect(toastMessages()).toEqual(['Deleted desktop "Secret Desktop".']);
    expect(navigateTo).toHaveBeenCalledWith('/projects/proj-1/desktops');
  });

  it('Retry Delete is offered only while the caller still holds Owner authority', async () => {
    const { el, deleteUrls } = await mount([hubError(503, 'broker_teardown_failed')]);
    await clickDelete(el, deleteUrls, 1);
    expect(q(el, 'desktop-delete-btn')?.textContent?.trim()).toBe('Retry Delete');

    el.pageData = {
      path: '/projects/proj-1/desktops/desk-1',
      title: 'Desktop',
      user: { id: 'viewer-1', email: 'viewer@example.com', name: 'Viewer' },
    };
    await new Promise((r) => setTimeout(r, 20));
    await el.updateComplete;
    expect(q(el, 'desktop-delete-btn')).toBeNull();
  });
});
