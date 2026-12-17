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

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import './profile-connected-apps.js';
import type { ScionPageProfileConnectedApps, OAuthGrantItem } from './profile-connected-apps.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('scion-page-profile-connected-apps', () => {
  let el: ScionPageProfileConnectedApps;
  let fetchMock: ReturnType<typeof vi.fn<typeof fetch>>;

  const sampleGrants: OAuthGrantItem[] = [
    {
      id: 'grant-1',
      client_id: 'https://claude.ai/oauth/client.json',
      client_name: 'Claude',
      client_kind: 'cimd',
      scopes: ['mcp:messaging'],
      boundary_kind: 'hub',
      created_at: '2026-12-16T10:00:00Z',
      last_used_at: '2026-12-16T11:30:00Z',
    },
    {
      id: 'grant-2',
      client_id: 'scion_dcr_abc',
      client_name: 'MCP Inspector',
      client_kind: 'dcr',
      scopes: ['mcp:messaging:read'],
      boundary_kind: 'project',
      project_id: 'proj-1',
      created_at: '2026-12-16T09:00:00Z',
    },
  ];

  beforeEach(() => {
    fetchMock = vi.fn<typeof fetch>();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    el?.remove();
    vi.restoreAllMocks();
  });

  async function mount(grants: OAuthGrantItem[]): Promise<ScionPageProfileConnectedApps> {
    fetchMock.mockImplementation((input: string | URL | Request, init?: RequestInit) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url === '/api/v1/users/me/oauth-grants' && (!init?.method || init.method === 'GET')) {
        return Promise.resolve(jsonResponse({ grants }));
      }
      if (url.startsWith('/api/v1/users/me/oauth-grants/') && init?.method === 'DELETE') {
        return Promise.resolve(new Response(null, { status: 204 }));
      }
      if (url === '/api/v1/projects') {
        return Promise.resolve(
          jsonResponse({ projects: [{ id: 'proj-1', name: 'Alpha Project' }] })
        );
      }
      return Promise.resolve(new Response(null, { status: 404 }));
    });

    el = document.createElement(
      'scion-page-profile-connected-apps'
    ) as ScionPageProfileConnectedApps;
    document.body.appendChild(el);

    await vi.waitFor(() => {
      const done =
        el.shadowRoot?.querySelector('[data-grant-list]') ||
        el.shadowRoot?.querySelector('[data-empty-grants]');
      expect(done).not.toBeNull();
    });
    await el.updateComplete;
    return el;
  }

  it('renders authorized MCP clients with badges, scopes, and boundary details', async () => {
    await mount(sampleGrants);

    const cards = el.shadowRoot!.querySelectorAll('[data-grant-id]');
    expect(cards.length).toBe(2);

    const firstText = cards[0].textContent || '';
    expect(firstText).toContain('Claude');
    expect(firstText).toContain('Verified CIMD domain');
    expect(firstText).toContain('mcp:messaging');
    expect(firstText).toContain('All projects (Hub)');

    const secondText = cards[1].textContent || '';
    expect(secondText).toContain('MCP Inspector');
    expect(secondText).toContain('Dynamic client');
    expect(secondText).toContain('mcp:messaging:read');
    expect(secondText).toContain('Project: Alpha Project');
  });

  it('revokes a grant via DELETE and removes it from the list', async () => {
    await mount(sampleGrants);

    const revokeBtn = el.shadowRoot!.querySelector('[data-revoke-grant="grant-1"]') as HTMLElement;
    expect(revokeBtn).not.toBeNull();
    revokeBtn.click();

    await vi.waitFor(() => {
      const cards = el.shadowRoot!.querySelectorAll('[data-grant-id]');
      expect(cards.length).toBe(1);
    });

    const delCall = fetchMock.mock.calls.find(
      (c) => c[0] === '/api/v1/users/me/oauth-grants/grant-1' && c[1]?.method === 'DELETE'
    );
    expect(delCall).toBeDefined();
    expect(el.shadowRoot!.querySelector('[data-grant-id="grant-1"]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-grant-id="grant-2"]')).not.toBeNull();
  });

  it('renders empty state when user has no connected MCP apps', async () => {
    await mount([]);

    const empty = el.shadowRoot!.querySelector('[data-empty-grants]');
    expect(empty).not.toBeNull();
    expect(empty?.textContent).toContain('No connected MCP apps');
  });
});
