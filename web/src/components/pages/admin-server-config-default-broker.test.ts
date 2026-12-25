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
 * Unit tests for dangling `default_runtime_broker` warning callout in Admin
 * Server Config.
 */

import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import { requestUrl } from '../../client/__fixtures__/request-url.js';
import type { ScionPageAdminServerConfig } from './admin-server-config.js';

interface MockBroker {
  id: string;
  name: string;
  slug: string;
  status: string;
}

function stubAdminFetch(opts: { defaultRuntimeBroker: string; brokers: MockBroker[] }): void {
  const json = (body: unknown, status = 200) =>
    Promise.resolve(
      new Response(JSON.stringify(body), {
        status,
        headers: { 'Content-Type': 'application/json' },
      })
    );

  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL) => {
      const url = new URL(requestUrl(input), 'http://hub.example.com');
      if (url.pathname === '/api/v1/admin/server-config') {
        return json({
          schema_version: '1',
          default_runtime_broker: opts.defaultRuntimeBroker,
          server: {
            mode: 'standalone',
            hub: { port: 8080, host: '0.0.0.0' },
            broker: { enabled: false },
            database: { driver: 'sqlite' },
            auth: { dev_mode: false },
            storage: { provider: 'local' },
            secrets: { provider: 'env' },
          },
          telemetry: { enabled: false },
        });
      }
      if (url.pathname === '/api/v1/runtime-brokers') {
        return json({ brokers: opts.brokers });
      }
      if (url.pathname === '/api/v1/admin/server-config/schema') {
        return json({ sections: { agent_defaults: { koanf_paths: ['default_runtime_broker'] } } });
      }
      if (url.pathname === '/api/v1/auth/admin-status') {
        return json({ isAdmin: true, permissions: ['*'] });
      }
      return json({});
    })
  );
}

async function mountAdminConfig(): Promise<ScionPageAdminServerConfig> {
  const el = document.createElement('scion-page-admin-server-config') as ScionPageAdminServerConfig;
  document.body.appendChild(el);
  await vi.waitFor(() => {
    const label = Array.from(el.shadowRoot?.querySelectorAll('label') ?? []).find(
      (l) => l.textContent?.trim() === 'Default Runtime Broker'
    );
    expect(label).toBeDefined();
  });
  return el;
}

describe('Admin Server Config: dangling default_runtime_broker warning', () => {
  beforeAll(async () => {
    await import('./admin-server-config.js');
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    document.body.innerHTML = '';
  });

  it('shows warning callout when configured default_runtime_broker does not match any broker', async () => {
    stubAdminFetch({
      defaultRuntimeBroker: 'deleted-broker-99',
      brokers: [{ id: 'b-1', name: 'Live Broker', slug: 'live-broker', status: 'online' }],
    });

    const el = await mountAdminConfig();
    await vi.waitFor(() => {
      const warn = el.shadowRoot?.querySelector(
        '[data-testid="default-runtime-broker-dangling-warning"]'
      );
      expect(warn).not.toBeNull();
      const text = (warn!.textContent ?? '').replace(/\s+/g, ' ').trim();
      expect(text).toContain('Configured broker deleted-broker-99 no longer exists.');
      expect(text).toContain(
        'Agent creation will fall back to automatic selection until cleared or updated.'
      );
    });
  });

  it('shows warning callout when configured default_runtime_broker exists and broker list is empty', async () => {
    stubAdminFetch({
      defaultRuntimeBroker: 'orphan-broker',
      brokers: [],
    });

    const el = await mountAdminConfig();
    await vi.waitFor(() => {
      const warn = el.shadowRoot?.querySelector(
        '[data-testid="default-runtime-broker-dangling-warning"]'
      );
      expect(warn).not.toBeNull();
      const text = (warn!.textContent ?? '').replace(/\s+/g, ' ').trim();
      expect(text).toContain('Configured broker orphan-broker no longer exists.');
    });
  });

  it('hides warning callout when default_runtime_broker is empty or matches by id, name, or slug', async () => {
    const brokers = [{ id: 'b-1', name: 'Live Broker', slug: 'live-broker', status: 'online' }];

    for (const val of ['', 'b-1', 'LIVE BROKER', 'live-broker']) {
      stubAdminFetch({ defaultRuntimeBroker: val, brokers });
      const el = await mountAdminConfig();
      // Give runtime brokers fetch time to settle
      await new Promise((r) => setTimeout(r, 20));
      await el.updateComplete;
      expect(
        el.shadowRoot?.querySelector('[data-testid="default-runtime-broker-dangling-warning"]')
      ).toBeNull();
      el.remove();
    }
  });
});
