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
import { API_RATE_LIMITS_FLAG, setFeatureFlag } from '../../utils/feature-flags.js';

type ConfigHost = HTMLElement & {
  updateComplete: Promise<unknown>;
  populateForm(data: Record<string, unknown>): void;
  buildLayer1Payload(): Record<string, unknown>;
  buildSavePayload(): Record<string, unknown>;
  settingsTier: 'db' | 'file';
  loading: boolean;
  activeTab: string;
  layer1Baseline: Record<string, unknown> | null;
  sectionKoanfPaths: Record<string, string[]> | null;
  loadedRevisions: Record<string, number>;
};

describe('admin server config API Rate Limits section', () => {
  beforeAll(async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          new Response(JSON.stringify({}), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        )
      )
    );
    await import('./admin-server-config.js');
  }, 30_000);

  afterEach(() => {
    setFeatureFlag(API_RATE_LIMITS_FLAG, false);
    document.body.innerHTML = '';
    vi.restoreAllMocks();
  });

  async function mount(data: Record<string, unknown>, flagOn: boolean): Promise<ConfigHost> {
    setFeatureFlag(API_RATE_LIMITS_FLAG, flagOn);
    const el = document.createElement('scion-page-admin-server-config') as ConfigHost;
    document.body.appendChild(el);
    el.loading = false;
    el.activeTab = 'hub';
    el.settingsTier = 'db';
    el.populateForm(data);
    el.sectionKoanfPaths = {
      api_rate_limits: [
        'server.hub.api_rate_limits.hub_requests_per_minute',
        'server.hub.api_rate_limits.hub_burst',
        'server.hub.api_rate_limits.default_project_requests_per_minute',
        'server.hub.api_rate_limits.default_project_burst',
        'server.hub.api_rate_limits.max_project_requests_per_minute',
      ],
    };
    el.layer1Baseline = el.buildLayer1Payload();
    await el.updateComplete;
    return el;
  }

  it('hides the API Rate Limits section when hub.api_rate_limits is off', async () => {
    const el = await mount({ settings_tier: 'db' }, false);
    expect(el.shadowRoot!.querySelector('[data-section="api-rate-limits"]')).toBeNull();
  });

  it('renders all 5 numeric inputs with per-replica and 0=unlimited notes when enabled', async () => {
    const el = await mount(
      {
        settings_tier: 'db',
        server: {
          hub: {
            api_rate_limits: {
              hub_requests_per_minute: 1200,
              hub_burst: 2400,
              default_project_requests_per_minute: 300,
              default_project_burst: 600,
              max_project_requests_per_minute: 600,
            },
          },
        },
      },
      true
    );

    const section = el.shadowRoot!.querySelector('[data-section="api-rate-limits"]');
    expect(section).not.toBeNull();
    const text = section!.textContent!.replace(/\s+/g, ' ');
    expect(text).toContain('per Hub replica');
    expect(text).toContain('0 or leave empty for unlimited');

    const expected: Record<string, string> = {
      'server.hub.api_rate_limits.hub_requests_per_minute': '1200',
      'server.hub.api_rate_limits.hub_burst': '2400',
      'server.hub.api_rate_limits.default_project_requests_per_minute': '300',
      'server.hub.api_rate_limits.default_project_burst': '600',
      'server.hub.api_rate_limits.max_project_requests_per_minute': '600',
    };
    for (const [field, val] of Object.entries(expected)) {
      const input = section!.querySelector(`[data-field="${field}"]`);
      expect(input, `missing input ${field}`).not.toBeNull();
      expect(input!.getAttribute('value')).toBe(val);
    }
  });

  it('sends only changed api_rate_limits fields in buildSavePayload', async () => {
    const el = await mount(
      {
        settings_tier: 'db',
        server: {
          hub: {
            api_rate_limits: {
              hub_requests_per_minute: 600,
            },
          },
        },
      },
      true
    );

    const unchanged = el.buildSavePayload();
    const serverBefore = unchanged.server as Record<string, Record<string, unknown>> | undefined;
    expect(serverBefore?.hub?.api_rate_limits).toBeUndefined();

    const input = el.shadowRoot!.querySelector(
      '[data-field="server.hub.api_rate_limits.max_project_requests_per_minute"]'
    ) as HTMLInputElement;
    expect(input).not.toBeNull();
    input.value = '250';
    input.dispatchEvent(new Event('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;

    const changed = el.buildSavePayload();
    const serverAfter = changed.server as Record<string, Record<string, unknown>>;
    expect(serverAfter?.hub?.api_rate_limits).toEqual({
      max_project_requests_per_minute: 250,
    });
  });
});
