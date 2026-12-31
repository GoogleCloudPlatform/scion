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
import { requestUrl } from '../../client/__fixtures__/request-url.js';
import { API_RATE_LIMITS_FLAG, setFeatureFlag } from '../../utils/feature-flags.js';

interface Internals {
  projectId: string;
  updateComplete: Promise<unknown>;
  handleSaveConfig: () => Promise<void>;
  configAPIRateLimitRPM: number | null;
  configAPIRateLimitBurst: number | null;
  settingsError: string | null;
}

let stored: Record<string, unknown> = {};
let resolvedSettingsMap: Record<string, unknown> = {};
let puts: Array<Record<string, unknown>> = [];
let nextPutError: { status: number; body: unknown } | null = null;

function stubFetch(): void {
  const json = (body: unknown, status = 200): Promise<Response> =>
    Promise.resolve(
      new Response(JSON.stringify(body), {
        status,
        headers: { 'Content-Type': 'application/json' },
      })
    );
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const path = new URL(requestUrl(input), 'http://hub.example.com').pathname;
      if (init?.method === 'PUT' && path.endsWith('/settings') && typeof init.body === 'string') {
        const body = JSON.parse(init.body) as Record<string, unknown>;
        puts.push(body);
        if (nextPutError) {
          const err = nextPutError;
          nextPutError = null;
          return json(err.body, err.status);
        }
        stored = { ...stored, ...body };
        for (const k of Object.keys(stored)) if (stored[k] === null) delete stored[k];
        return json(stored);
      }
      if (path.endsWith('/settings/resolved')) {
        return json({ projectId: 'proj-1', project: stored, settings: resolvedSettingsMap });
      }
      if (path.endsWith('/settings')) return json(stored);
      if (path.includes('/templates')) {
        return json({ templates: [], page: 1, pageSize: 100, total: 0 });
      }
      if (/\/api\/v1\/projects\/[^/]+$/.test(path)) {
        return json({
          id: 'proj-1',
          name: 'Test Project',
          slug: 'test-project',
          _capabilities: { actions: ['update', 'manage'] },
        });
      }
      return json({});
    })
  );
}

describe('project settings API Rate Limits fields', () => {
  beforeAll(async () => {
    stubFetch();
    await import('./project-settings.js');
  }, 30_000);

  afterEach(() => {
    setFeatureFlag(API_RATE_LIMITS_FLAG, false);
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  async function mount(
    settings: Record<string, unknown>,
    flagOn: boolean,
    resolved: Record<string, unknown> = {}
  ): Promise<HTMLElement & Internals> {
    setFeatureFlag(API_RATE_LIMITS_FLAG, flagOn);
    stored = { ...settings };
    resolvedSettingsMap = resolved;
    puts = [];
    nextPutError = null;
    stubFetch();
    vi.spyOn(console, 'error').mockImplementation(() => {});
    const el = document.createElement('scion-page-project-settings') as HTMLElement & Internals;
    el.projectId = 'proj-1';
    document.body.appendChild(el);
    await el.updateComplete;
    await new Promise((resolve) => setTimeout(resolve, 400));
    await el.updateComplete;
    return el;
  }

  it('hides API rate-limit inputs when hub.api_rate_limits is off', async () => {
    const el = await mount({}, false);
    expect(
      el.shadowRoot!.querySelector('[data-testid="project-api-rate-limits-section"]')
    ).toBeNull();
  });

  it('renders API rate-limit inputs with Hub default and ceiling when enabled', async () => {
    const el = await mount({ apiRateLimitRequestsPerMinute: 120, apiRateLimitBurst: 200 }, true, {
      'scion.dev/api-rate-limit-requests-per-minute': {
        projectSet: true,
        projectValue: '120',
        hubDefault: 'present',
        hubValue: 60,
        ceiling: 300,
      },
      'scion.dev/api-rate-limit-burst': {
        projectSet: true,
        projectValue: '200',
        hubDefault: 'present',
        hubValue: 100,
        ceiling: null,
      },
    });

    const section = el.shadowRoot!.querySelector('[data-testid="project-api-rate-limits-section"]');
    expect(section).not.toBeNull();
    const text = section!.textContent!.replace(/\s+/g, ' ');
    expect(text).toContain('API Rate Limit — Requests / Minute');
    expect(text).toContain('Hub ceiling: 300.');
    expect(text).toContain('API Rate Limit — Burst');
    expect(el.configAPIRateLimitRPM).toBe(120);
    expect(el.configAPIRateLimitBurst).toBe(200);
  });

  it('sends changed rate-limit values on save and surfaces limit_exceeds_hub_ceiling error', async () => {
    const el = await mount({}, true);
    el.configAPIRateLimitRPM = 500;
    el.configAPIRateLimitBurst = 1000;

    nextPutError = {
      status: 400,
      body: {
        error: {
          code: 'limit_exceeds_hub_ceiling',
          message: 'apiRateLimitRequestsPerMinute (500) exceeds hub ceiling (300)',
        },
      },
    };
    await el.handleSaveConfig();
    await el.updateComplete;

    expect(puts).toHaveLength(1);
    expect(puts[0]).toMatchObject({
      apiRateLimitRequestsPerMinute: 500,
      apiRateLimitBurst: 1000,
    });
    expect(el.settingsError).toContain('exceeds hub ceiling (300)');
  });
});
