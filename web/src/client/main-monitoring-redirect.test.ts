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
 * Router-level verification of Monitoring redirects and gate ordering:
 * a hub admin (not super-admin) loading /admin/diagnostics through the real
 * main.ts preloadInitialRoute + renderRoute path is redirected to
 * /admin/monitoring/diagnostics, passes the Monitoring route guard, and
 * falls back to /admin/monitoring/health rather than bouncing to /.
 */

import { describe, it, expect, vi, beforeAll, afterAll } from 'vitest';
import type { MockInstance } from 'vitest';

vi.mock('../components/pages/health-dashboard.js', () => {
  if (!customElements.get('scion-page-health-dashboard')) {
    customElements.define('scion-page-health-dashboard', class extends HTMLElement {});
  }
  return {};
});

vi.mock('../components/pages/metrics-dashboard.js', () => {
  if (!customElements.get('scion-page-metrics')) {
    customElements.define('scion-page-metrics', class extends HTMLElement {});
  }
  return {};
});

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

describe('main.ts Monitoring legacy redirects', () => {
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
          return Promise.resolve(
            json({
              isAdmin: true,
              isSuperAdmin: false,
              permissions: ['hub.health.read', 'hub.metrics.read'],
            })
          );
        }
        if (path === '/api/v1/system/status') return Promise.resolve(json({ complete: true }));
        if (path === '/auth/me') {
          return Promise.resolve(json({ id: 'u-hub', email: 'hub@example.com', name: 'Hub' }));
        }
        return Promise.resolve(json({}, 404));
      })
    );
    window.history.replaceState({}, '', '/admin/diagnostics');
    document.body.innerHTML =
      '<div id="app"></div><script id="__SCION_DATA__" type="application/json">' +
      JSON.stringify({
        path: '/admin/diagnostics',
        title: 'Scion',
        user: { id: 'u-hub', email: 'hub@example.com', name: 'Hub', role: 'member' },
      }) +
      '</script>';
  });

  afterAll(() => {
    infoSpy.mockRestore();
    vi.unstubAllGlobals();
  });

  it('redirects a hub admin on /admin/diagnostics to /admin/monitoring/health without falling back to /', async () => {
    const main = await import('./main.js');

    await vi.waitFor(() => {
      const page = document.querySelector('scion-page-admin-monitoring');
      expect(page).not.toBeNull();
      expect(window.location.pathname).toBe('/admin/monitoring/health');
      expect(page!.shadowRoot?.querySelector('scion-page-health-dashboard')).not.toBeNull();
    }, WAIT);

    expect(document.querySelector('scion-page-home')).toBeNull();

    // In-app navigation to /metrics redirects to /admin/monitoring/metrics.
    main.navigateTo('/metrics');
    await vi.waitFor(() => {
      const page = document.querySelector('scion-page-admin-monitoring');
      expect(page).not.toBeNull();
      expect(window.location.pathname).toBe('/admin/monitoring/metrics');
      expect(page!.shadowRoot?.querySelector('scion-page-metrics')).not.toBeNull();
    }, WAIT);
  }, 15_000);
});
