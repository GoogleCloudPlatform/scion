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
 * Create Agent service-account picker with Runtime Brokers:
 * - lists verified project/hub service accounts without querying retired
 *   profile-based assignStatus parameters;
 * - preserves an explicit service-account pick when switching Runtime Brokers.
 */

import { describe, it, expect, vi, afterEach } from 'vitest';
import { requestUrl } from '../../client/__fixtures__/request-url.js';
import { createInternals, formField } from './__fixtures__/agent-create-internals.js';

type MountedEl = HTMLElement & { updateComplete: Promise<unknown> };

interface AgentCreateInternals {
  brokerId: string;
  gcpServiceAccountId: string;
  gcpIdentityUserSet: boolean;
}

const K8S_BROKER = {
  id: 'broker-k8s',
  name: 'k8s-broker',
  status: 'online',
  runtimeTarget: { id: 'rt-k8s', type: 'kubernetes' },
};

const DOCKER_BROKER = {
  id: 'broker-docker',
  name: 'docker-broker',
  status: 'online',
  runtimeTarget: { id: 'rt-docker', type: 'docker' },
};

function account(id: string) {
  return {
    id,
    scope: 'project',
    scopeId: 'p1',
    email: `${id}@example.com`,
    projectId: 'gcp-proj',
    displayName: '',
    defaultScopes: [],
    verified: true,
    verifiedAt: '2026-01-01T00:00:00Z',
    createdBy: 'user-1',
    createdAt: '2026-01-01T00:00:00Z',
  };
}

function stubFetch(brokers = [K8S_BROKER, DOCKER_BROKER]): { listUrls: URL[] } {
  const listUrls: URL[] = [];
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL) => {
      const raw = requestUrl(input);
      const ok = (body: unknown) =>
        Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(body) } as Response);
      if (raw.includes('/api/v1/projects?')) return ok({ projects: [{ id: 'p1', name: 'P1' }] });
      if (raw.includes('/api/v1/runtime-brokers')) return ok({ brokers });
      if (raw.endsWith('/settings/resolved')) {
        return Promise.resolve({
          ok: false,
          status: 404,
          json: () => Promise.resolve({}),
        } as Response);
      }
      if (raw.endsWith('/api/v1/projects/p1/settings')) {
        return ok({
          defaultGCPIdentityMode: 'assign',
          defaultGCPIdentityServiceAccountID: 'sa-a',
        });
      }
      if (raw.includes('/gcp-service-accounts')) {
        listUrls.push(new URL(raw, 'http://hub.example.com'));
        return ok({ items: ['sa-a', 'sa-b', 'sa-c'].map((id) => account(id)) });
      }
      return ok({ templates: [], harnessConfigs: [] });
    })
  );
  return { listUrls };
}

async function settle(el: MountedEl): Promise<void> {
  for (let i = 0; i < 3; i++) {
    await new Promise((r) => setTimeout(r, 0));
    await el.updateComplete;
  }
}

async function mount(): Promise<MountedEl> {
  await import('./agent-create.js');
  const el = document.createElement('scion-page-agent-create') as MountedEl;
  document.body.appendChild(el);
  await settle(el);
  return el;
}

function saSelect(el: MountedEl): Element {
  const select = formField(el, 'Service Account')?.querySelector('sl-select');
  if (!select) throw new Error('Service Account select not rendered');
  return select;
}

function options(el: MountedEl): Array<[string, string]> {
  return Array.from(saSelect(el).querySelectorAll('sl-option')).map((o) => [
    o.getAttribute('value') ?? '',
    (o.textContent ?? '').replace(/\s+/g, ' ').trim(),
  ]);
}

afterEach(() => {
  vi.unstubAllGlobals();
  document.body.innerHTML = '';
});

describe('Create Agent: service-account picker with Runtime Brokers', () => {
  it('lists verified service accounts without querying legacy profile assignStatus', async () => {
    const { listUrls } = stubFetch([K8S_BROKER]);
    const el = await mount();

    expect(listUrls.length).toBeGreaterThanOrEqual(1);
    expect(listUrls.some((u) => u.searchParams.has('assignStatus'))).toBe(false);
    expect(listUrls.some((u) => u.searchParams.has('profile'))).toBe(false);
    expect(options(el)).toEqual([
      ['sa-a', 'sa-a@example.com'],
      ['sa-b', 'sa-b@example.com'],
      ['sa-c', 'sa-c@example.com'],
    ]);
  });

  it('preserves the chosen service account when switching between Kubernetes and Docker brokers', async () => {
    const { listUrls } = stubFetch([K8S_BROKER, DOCKER_BROKER]);
    const el = await mount();
    const page = createInternals<AgentCreateInternals>(el);

    const select = saSelect(el);
    (select as HTMLElement & { value: string }).value = 'sa-b';
    select.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
    await settle(el);

    expect(page.gcpServiceAccountId).toBe('sa-b');
    expect(page.gcpIdentityUserSet).toBe(true);

    page.brokerId = DOCKER_BROKER.id;
    await settle(el);
    expect(page.gcpServiceAccountId).toBe('sa-b');
    expect(page.gcpIdentityUserSet).toBe(true);

    page.brokerId = K8S_BROKER.id;
    await settle(el);
    expect(page.gcpServiceAccountId).toBe('sa-b');
    expect(listUrls.some((u) => u.searchParams.has('assignStatus'))).toBe(false);
  });
}, 30000);
