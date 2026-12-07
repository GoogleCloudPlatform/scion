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
 * Environment overrides on the Federation page (ptone/scion#3837). The page
 * reads env_overrides and env_values from the server-config GET it already
 * makes; bodies mirror pkg/hub.
 */
import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import type { ScionPageAdminFederation } from './admin-federation.js';
import settingsSchema from '../../../../pkg/config/schemas/settings-v1.schema.json';

const FED = 'server.federation';

function makeConfig(extra: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    federation: {
      enabled: true,
      algorithms: ['RS256'],
      refresh_interval: '1h',
      debounce_interval: '5s',
      trusted_issuers: [{ issuer_url: 'https://a.example.com', issuer_type: 'hub' }],
    },
    ...extra,
  };
}

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

interface Handler {
  fetch: (url: string | URL | Request, init?: RequestInit) => Promise<Response>;
  puts: Record<string, unknown>[];
}

function createHandler(config: Record<string, unknown>): Handler {
  const puts: Record<string, unknown>[] = [];
  return {
    puts,
    fetch: (url, init): Promise<Response> => {
      const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
      if (path.endsWith('/api/v1/admin/server-config/schema')) {
        return Promise.resolve(json({ sections: {} }));
      }
      if (path.includes('/api/v1/admin/server-config')) {
        if (init?.method === 'PUT') {
          puts.push(JSON.parse(init.body as string));
          return Promise.resolve(json({}));
        }
        return Promise.resolve(json(config));
      }
      return Promise.resolve(json({}));
    },
  };
}

type FedElement = InstanceType<typeof ScionPageAdminFederation>;

let element: FedElement | null = null;

async function createComponent(handler: Handler): Promise<FedElement> {
  vi.stubGlobal('fetch', vi.fn(handler.fetch));
  const el = document.createElement('scion-page-admin-federation') as FedElement;
  document.body.appendChild(el);
  element = el;
  await vi.waitFor(() => {
    expect((el as unknown as { loading: boolean }).loading).toBe(false);
  });
  await el.updateComplete;
  return el;
}

function norm(s: string | null | undefined): string {
  return (s ?? '').replace(/\s+/g, ' ').trim();
}

/** The .form-field whose label (or switch) names the field. */
function field(el: FedElement, label: string): Element {
  const fields = Array.from(el.shadowRoot!.querySelectorAll('.form-field'));
  const found = fields.find(
    (f) =>
      norm(f.querySelector(':scope > label')?.textContent) === label ||
      (label === 'Enabled' && norm(f.querySelector('.hint')?.textContent).startsWith('Enable or'))
  );
  if (!found) throw new Error(`no field ${label}`);
  return found;
}

async function save(el: FedElement): Promise<void> {
  await (el as unknown as { save(): Promise<void> }).save();
  await el.updateComplete;
}

describe('Federation page env overrides (ptone/scion#3837)', () => {
  beforeAll(async () => {
    vi.stubGlobal('fetch', vi.fn(createHandler(makeConfig()).fetch));
    await import('./admin-federation.js');
  });

  afterEach(() => {
    element?.remove();
    element = null;
    vi.restoreAllMocks();
  });

  it('shows no env badge when the environment sets no federation key (control)', async () => {
    const el = await createComponent(createHandler(makeConfig({ settings_tier: 'db' })));
    expect(el.shadowRoot!.querySelectorAll('.env-badge').length).toBe(0);
    expect(field(el, 'Refresh Interval').querySelector('sl-input')).not.toBeNull();
  });

  it('DB tier: ignores env_overrides/env_values for Layer-1 federation fields', async () => {
    const el = await createComponent(
      createHandler(
        makeConfig({
          settings_tier: 'db',
          env_overrides: [`${FED}.refresh_interval`, `${FED}.trusted_issuers`],
          env_values: { [`${FED}.refresh_interval`]: { value: '2h', in_effect: false } },
        })
      )
    );
    const f = field(el, 'Refresh Interval');
    expect(f.querySelector('.env-badge')).toBeNull();
    expect(f.querySelector('.env-value-not-in-effect')).toBeNull();
    expect(f.querySelector('sl-input')).not.toBeNull();
    expect(f.querySelector('.read-only-value')).toBeNull();
    expect(el.shadowRoot!.querySelectorAll('.env-badge').length).toBe(0);
  });

  it('DB tier: edits to federation fields are saved normally', async () => {
    const handler = createHandler(
      makeConfig({
        settings_tier: 'db',
        env_overrides: [`${FED}.refresh_interval`],
        env_values: { [`${FED}.refresh_interval`]: { value: '2h', in_effect: false } },
      })
    );
    const el = await createComponent(handler);
    (el as unknown as { refreshInterval: string }).refreshInterval = '3h';
    await save(el);
    expect(handler.puts).toEqual([
      { federation: { refresh_interval: '3h' }, expected_revisions: { federation: 0 } },
    ]);
  });

  it('file tier: federation fields stay editable even if env_overrides lists them', async () => {
    const handler = createHandler(
      makeConfig({
        settings_tier: 'file',
        env_overrides: [`${FED}.algorithms`, `${FED}.debounce_interval`],
        env_values: {
          [`${FED}.algorithms`]: { value: ['ES256'], in_effect: true, saved_differs: true },
          [`${FED}.debounce_interval`]: { value: '9s', in_effect: true },
        },
      })
    );
    const el = await createComponent(handler);
    expect(field(el, 'Algorithms').querySelector('sl-select')).not.toBeNull();
    expect(field(el, 'Algorithms').querySelector('.read-only-badge')).toBeNull();
    const page = el as unknown as { debounceInterval: string; refreshInterval: string };
    page.debounceInterval = '7s';
    page.refreshInterval = '2h';
    await save(el);
    expect(handler.puts).toEqual([
      { federation: { debounce_interval: '7s', refresh_interval: '2h' } },
    ]);
  });

  it('the settings schema names the env var of every global federation key', () => {
    const defs = (
      settingsSchema as unknown as {
        $defs: Record<string, { properties: Record<string, Record<string, unknown>> }>;
      }
    ).$defs;
    const props = defs.serverFederation.properties;
    expect({
      enabled: props.enabled['x-env-var'],
      algorithms: props.algorithms['x-env-var'],
      refresh_interval: props.refresh_interval['x-env-var'],
      debounce_interval: props.debounce_interval['x-env-var'],
    }).toEqual({
      enabled: 'SCION_SERVER_FEDERATION_ENABLED',
      algorithms: 'SCION_SERVER_FEDERATION_ALGORITHMS',
      refresh_interval: 'SCION_SERVER_FEDERATION_REFRESHINTERVAL',
      debounce_interval: 'SCION_SERVER_FEDERATION_DEBOUNCEINTERVAL',
    });
  });
});
