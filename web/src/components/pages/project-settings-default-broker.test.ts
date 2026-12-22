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
 * Default Runtime Broker selection capability handling in project settings
 * (ptone/scion#11072, follow-up to ptone/scion#1531).
 */

import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';

interface MockProject {
  id: string;
  name: string;
  slug: string;
  defaultRuntimeBrokerId?: string;
  _capabilities?: { actions: string[] };
}

const BROKERS = [
  {
    id: 'broker-1',
    name: 'Primary Broker',
    slug: 'primary-broker',
    status: 'online',
    lastHeartbeat: '2026-01-01T00:00:00Z',
    providerStatus: 'online',
  },
  {
    id: 'broker-2',
    name: 'Secondary Broker',
    slug: 'secondary-broker',
    status: 'online',
    lastHeartbeat: '2026-01-01T00:00:00Z',
    providerStatus: 'online',
  },
];

let currentProject: MockProject;
let patchResponseCapabilities: { actions: string[] } | undefined;
let patchError: { status: number; body: unknown } | null = null;
let patchCalls: Array<{ url: string; method: string; body: unknown }> = [];

function json(body: unknown, status = 200): Promise<Response> {
  return Promise.resolve(
    new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    })
  );
}

function handler(url: string | URL | Request, init?: RequestInit): Promise<Response> {
  const path = typeof url === 'string' ? url : url instanceof URL ? url.pathname : url.url;
  const method = (init?.method ?? 'GET').toUpperCase();

  if (path.includes('/runtime-brokers')) {
    return json({ brokers: BROKERS });
  }
  if (path.includes('/settings/resolved')) {
    return json({ project: {}, settings: {} });
  }
  if (path.includes('/templates')) {
    return json({ templates: [], page: 1, pageSize: 100, total: 0 });
  }
  if (path.match(/\/api\/v1\/projects\/[^/?]+($|\?)/)) {
    if (method === 'PATCH') {
      const parsed = typeof init?.body === 'string' ? (JSON.parse(init.body) as unknown) : null;
      patchCalls.push({ url: path, method, body: parsed });
      if (patchError) {
        return json(patchError.body, patchError.status);
      }
      const defaultRuntimeBrokerId = (parsed as { defaultRuntimeBrokerId?: string })
        ?.defaultRuntimeBrokerId;
      if (defaultRuntimeBrokerId !== undefined) {
        currentProject = { ...currentProject, defaultRuntimeBrokerId };
      }
      // Simulate Hub PATCH omitting _capabilities by default, or returning updated
      // _capabilities when configured.
      const { _capabilities: _omit, ...wireProject } = currentProject;
      const responseProject =
        patchResponseCapabilities !== undefined
          ? { ...wireProject, _capabilities: patchResponseCapabilities }
          : wireProject;
      return json(responseProject, 200);
    }
    return json(currentProject);
  }
  return json({});
}

type SettingsEl = HTMLElement & {
  projectId: string;
  updateComplete: Promise<unknown>;
};

async function mount(): Promise<SettingsEl> {
  const el = document.createElement('scion-page-project-settings') as SettingsEl;
  el.projectId = currentProject.id;
  document.body.appendChild(el);
  await vi.waitFor(() => {
    const items = el.shadowRoot?.querySelectorAll('sl-tab-panel[name="brokers"] .broker-item');
    expect(items?.length).toBe(2);
  });
  await el.updateComplete;
  return el;
}

function brokerItems(el: SettingsEl): Element[] {
  return Array.from(
    el.shadowRoot?.querySelectorAll('sl-tab-panel[name="brokers"] .broker-item') ?? []
  );
}

describe('project settings handleSetDefaultBroker capability handling', () => {
  beforeAll(async () => {
    vi.stubGlobal('fetch', vi.fn(handler));
    await import('./project-settings.js');
  }, 30_000);

  beforeEach(() => {
    patchResponseCapabilities = undefined;
    patchError = null;
    patchCalls = [];
    currentProject = {
      id: 'proj-1',
      name: 'Test Project',
      slug: 'test-project',
      defaultRuntimeBrokerId: 'broker-1',
      _capabilities: { actions: ['read', 'update', 'manage'] },
    };
    vi.stubGlobal('fetch', vi.fn(handler));
    vi.spyOn(console, 'error').mockImplementation(() => {});
  });

  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('preserves existing _capabilities when the PATCH response omits them', async () => {
    const el = await mount();
    const secondary = brokerItems(el)[1];
    const setDefaultBtn = secondary?.querySelector(
      'sl-icon-button[label="Set as default"]'
    ) as HTMLElement | null;
    expect(setDefaultBtn).not.toBeNull();

    setDefaultBtn!.click();

    await vi.waitFor(() => {
      expect(brokerItems(el)[1]?.querySelector('.broker-default-badge')).not.toBeNull();
    });
    expect(patchCalls).toEqual([
      {
        url: '/api/v1/projects/proj-1',
        method: 'PATCH',
        body: { defaultRuntimeBrokerId: 'broker-2' },
      },
    ]);
    // Capabilities must be preserved so broker action controls remain rendered.
    expect(brokerItems(el)[1]?.querySelector('.broker-actions')).not.toBeNull();
  });

  it('prefers _capabilities returned in the PATCH response over stale local ones', async () => {
    patchResponseCapabilities = { actions: ['read'] };
    const el = await mount();
    const secondary = brokerItems(el)[1];
    const setDefaultBtn = secondary?.querySelector(
      'sl-icon-button[label="Set as default"]'
    ) as HTMLElement | null;
    expect(setDefaultBtn).not.toBeNull();

    setDefaultBtn!.click();

    await vi.waitFor(() => {
      expect(brokerItems(el)[1]?.querySelector('.broker-default-badge')).not.toBeNull();
    });
    // Updated capabilities dropped 'update' and 'manage', so broker action controls are removed.
    expect(brokerItems(el)[0]?.querySelector('.broker-actions')).toBeNull();
    expect(brokerItems(el)[1]?.querySelector('.broker-actions')).toBeNull();
  });

  it('prefers empty _capabilities ({ actions: [] }) in the PATCH response over stale local ones', async () => {
    patchResponseCapabilities = { actions: [] };
    const el = await mount();
    const secondary = brokerItems(el)[1];
    const setDefaultBtn = secondary?.querySelector(
      'sl-icon-button[label="Set as default"]'
    ) as HTMLElement | null;
    expect(setDefaultBtn).not.toBeNull();

    setDefaultBtn!.click();

    await vi.waitFor(() => {
      expect(brokerItems(el)[1]?.querySelector('.broker-default-badge')).not.toBeNull();
    });
    // Empty actions list in response must not fall back to stale local capabilities.
    expect(brokerItems(el)[0]?.querySelector('.broker-actions')).toBeNull();
    expect(brokerItems(el)[1]?.querySelector('.broker-actions')).toBeNull();
  });

  it('surfaces API error message in the UI when setting default broker fails and clears it on retry', async () => {
    patchError = {
      status: 400,
      body: {
        error: {
          code: 'validation_error',
          message: 'broker must be a provider of this project; provide it first',
        },
      },
    };
    const el = await mount();
    const secondary = brokerItems(el)[1];
    const setDefaultBtn = secondary?.querySelector(
      'sl-icon-button[label="Set as default"]'
    ) as HTMLElement | null;
    expect(setDefaultBtn).not.toBeNull();

    setDefaultBtn!.click();

    await vi.waitFor(() => {
      const alert = el.shadowRoot?.querySelector('[data-testid="broker-action-error"]');
      expect(alert).not.toBeNull();
      expect(alert?.getAttribute('role')).toBe('alert');
      expect(alert?.textContent).toContain(
        'broker must be a provider of this project; provide it first'
      );
    });
    // Default broker remains unchanged and the broker list stays visible.
    expect(brokerItems(el)).toHaveLength(2);
    expect(brokerItems(el)[0]?.querySelector('.broker-default-badge')).not.toBeNull();
    expect(brokerItems(el)[1]?.querySelector('.broker-default-badge')).toBeNull();

    // A subsequent successful retry clears the error alert.
    patchError = null;
    setDefaultBtn!.click();

    await vi.waitFor(() => {
      expect(brokerItems(el)[1]?.querySelector('.broker-default-badge')).not.toBeNull();
      expect(el.shadowRoot?.querySelector('[data-testid="broker-action-error"]')).toBeNull();
    });
  });
});
