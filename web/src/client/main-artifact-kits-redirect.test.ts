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
 * Router-level verification of the guarded legacy redirect from
 * /admin/artifact-build-packs -> /settings?tab=artifact-kits (ptone/scion#13344).
 */

import { describe, it, expect, vi, beforeAll, afterAll } from 'vitest';
import type { MockInstance } from 'vitest';
import { ARTIFACT_BUILD_PACKS_FLAG, setServerFlags } from '../utils/feature-flags.js';

class FakeEventSource extends EventTarget {
  readyState = 0;
  onopen: ((ev: Event) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  close(): void {
    this.readyState = 2;
  }
}

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const WAIT = { timeout: 5_000 };
let infoSpy: MockInstance<typeof console.info>;
let adminStatusPayload = {
  isAdmin: true,
  isSuperAdmin: false,
  permissions: ['hub.env_vars.read', 'template.list', 'hub.config.read'],
};

describe('main.ts /admin/artifact-build-packs guarded redirect', () => {
  beforeAll(() => {
    infoSpy = vi.spyOn(console, 'info');
    vi.stubGlobal('EventSource', FakeEventSource);
    vi.stubGlobal(
      'fetch',
      vi.fn((input: string | URL | Request) => {
        const raw =
          typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        const path = new URL(raw, 'http://localhost').pathname;
        if (path === '/api/v1/auth/admin-status') {
          return Promise.resolve(json(adminStatusPayload));
        }
        if (path === '/api/v1/system/status') return Promise.resolve(json({ complete: true }));
        if (path === '/auth/me') {
          return Promise.resolve(json({ id: 'u-hub', email: 'hub@example.com', name: 'Hub' }));
        }
        if (path === '/api/v1/admin/artifact-build-packs') {
          return Promise.resolve(json({ scope: 'hub', packs: [] }));
        }
        return Promise.resolve(json({}));
      })
    );
    window.history.replaceState({}, '', '/admin/artifact-build-packs');
    document.body.innerHTML =
      '<div id="app"></div><script id="__SCION_DATA__" type="application/json">' +
      JSON.stringify({
        path: '/admin/artifact-build-packs',
        title: 'Scion',
        experiments: { [ARTIFACT_BUILD_PACKS_FLAG]: true },
        user: { id: 'u-hub', email: 'hub@example.com', name: 'Hub', role: 'member' },
      }) +
      '</script>';
  });

  afterAll(() => {
    infoSpy.mockRestore();
    vi.unstubAllGlobals();
  });

  it('redirects eligible Hub admins to /settings?tab=artifact-kits, blocks non-admins, and 404s when experiment is off', async () => {
    const main = await import('./main.js');

    // 1. Eligible Hub admin with experiment ON -> redirected to /settings?tab=artifact-kits
    await vi.waitFor(() => {
      const page = document.querySelector('scion-page-settings');
      expect(page).not.toBeNull();
      expect(window.location.pathname).toBe('/settings');
      expect(window.location.search).toBe('?tab=artifact-kits');
      expect(page!.shadowRoot?.querySelector('scion-artifact-build-pack-catalog')).not.toBeNull();
    }, WAIT);

    // 2. Non-admin member with experiment ON -> denied and redirected to /
    adminStatusPayload = {
      isAdmin: false,
      isSuperAdmin: false,
      permissions: ['template.list'],
    };
    main.navigateTo('/admin/artifact-build-packs');
    await vi.waitFor(() => {
      expect(window.location.pathname).toBe('/');
      expect(document.querySelector('scion-page-home')).not.toBeNull();
    }, WAIT);

    // 3. Experiment OFF -> renders 404 with no redirect
    adminStatusPayload = {
      isAdmin: true,
      isSuperAdmin: true,
      permissions: ['hub.config.read'],
    };
    setServerFlags({ [ARTIFACT_BUILD_PACKS_FLAG]: false });
    main.navigateTo('/admin/artifact-build-packs');
    await vi.waitFor(() => {
      expect(document.querySelector('scion-page-404')).not.toBeNull();
      expect(window.location.pathname).toBe('/admin/artifact-build-packs');
    }, WAIT);
  }, 15_000);
});
