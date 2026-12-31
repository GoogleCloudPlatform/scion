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
import type {
  ScionPageProfileConnectedApps,
  OAuthGrantItem,
  MCPConnectionInfo,
} from './profile-connected-apps.js';

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('scion-page-profile-connected-apps', () => {
  let el: ScionPageProfileConnectedApps;
  let fetchMock: ReturnType<typeof vi.fn<typeof fetch>>;
  const originalClipboard = Object.getOwnPropertyDescriptor(navigator, 'clipboard');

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

  const defaultConnectionInfo: MCPConnectionInfo = {
    enabled: true,
    oauth_enabled: true,
    endpoint: 'https://mcp.example.com/mcp',
    listener_enabled: true,
  };

  beforeEach(() => {
    fetchMock = vi.fn<typeof fetch>();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    el?.remove();
    if (originalClipboard) {
      Object.defineProperty(navigator, 'clipboard', originalClipboard);
    } else {
      delete (navigator as unknown as Record<string, unknown>).clipboard;
    }
    vi.restoreAllMocks();
  });

  async function mount(
    grants: OAuthGrantItem[],
    connectionInfo: MCPConnectionInfo = defaultConnectionInfo
  ): Promise<ScionPageProfileConnectedApps> {
    fetchMock.mockImplementation((input: string | URL | Request, init?: RequestInit) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url === '/api/v1/mcp/connection-info' && (!init?.method || init.method === 'GET')) {
        return Promise.resolve(jsonResponse(connectionInfo));
      }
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
        el.shadowRoot?.querySelector('[data-empty-grants]') ||
        el.shadowRoot?.querySelector('[data-mcp-disabled-state]') ||
        el.shadowRoot?.querySelector('[data-oauth-disabled-note]');
      expect(done).not.toBeNull();
    });
    await el.updateComplete;
    return el;
  }

  it('renders Connect an MCP client with endpoint, OAuth badge, copyable snippets, and authorized grants', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText },
      configurable: true,
    });

    await mount(sampleGrants);

    const connectSection = el.shadowRoot!.querySelector('[data-mcp-connect-section]');
    expect(connectSection).not.toBeNull();
    expect(connectSection!.textContent).toContain('Connect an MCP client');
    expect(el.shadowRoot!.querySelector('[data-mcp-endpoint-url]')?.textContent).toBe(
      'https://mcp.example.com/mcp'
    );
    expect(el.shadowRoot!.querySelector('[data-mcp-auth-oauth-badge]')).not.toBeNull();
    expect(el.shadowRoot!.querySelector('[data-mcp-snippet="claude-code"]')?.textContent).toContain(
      'claude mcp add --transport http scion https://mcp.example.com/mcp'
    );

    const copyBtn = el.shadowRoot!.querySelector('[data-copy-mcp="endpoint"]') as HTMLElement;
    copyBtn.click();
    await vi.waitFor(() => {
      expect(writeText).toHaveBeenCalledWith('https://mcp.example.com/mcp');
    });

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

  it('renders disabled explanation and hides connection steps when MCP server is disabled', async () => {
    await mount([], { enabled: false, oauth_enabled: false, listener_enabled: false });

    const disabled = el.shadowRoot!.querySelector('[data-mcp-disabled-state]');
    expect(disabled).not.toBeNull();
    expect(disabled?.textContent).toContain('MCP Server is Disabled');
    expect(el.shadowRoot!.querySelector('[data-mcp-connect-section]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-mcp-endpoint-url]')).toBeNull();

    // Must not request OAuth grants when disabled.
    const grantsCall = fetchMock.mock.calls.find((c) => c[0] === '/api/v1/users/me/oauth-grants');
    expect(grantsCall).toBeUndefined();
  });

  it('notes OAuth is disabled and shows bearer-token placeholder snippets when hub.mcp_oauth is off', async () => {
    await mount([], {
      enabled: true,
      oauth_enabled: false,
      endpoint: 'https://mcp.example.com/mcp',
      listener_enabled: true,
    });

    expect(el.shadowRoot!.querySelector('[data-mcp-auth-oauth-disabled-badge]')).not.toBeNull();
    expect(el.shadowRoot!.querySelector('[data-oauth-disabled-note]')).not.toBeNull();
    const claudeSnippet =
      el.shadowRoot!.querySelector('[data-mcp-snippet="claude-code"]')?.textContent || '';
    expect(claudeSnippet).toContain('https://mcp.example.com/mcp');
    expect(claudeSnippet).toContain('SCION_MCP_TOKEN');
    // Never displays any real secret value.
    expect(claudeSnippet).not.toMatch(/scion_(pat|oat|ort|dev)_/);

    // Must not request OAuth grants when OAuth is off.
    const grantsCall = fetchMock.mock.calls.find((c) => c[0] === '/api/v1/users/me/oauth-grants');
    expect(grantsCall).toBeUndefined();
  });

  it('never fabricates an endpoint when server.mcp.public_url is unset', async () => {
    await mount([], {
      enabled: true,
      oauth_enabled: false,
      endpoint: '',
      listener_enabled: false,
    });

    expect(el.shadowRoot!.querySelector('[data-mcp-endpoint-url]')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-mcp-setup-steps]')).toBeNull();
    const unsetAlert = el.shadowRoot!.querySelector('[data-mcp-endpoint-unset]');
    expect(unsetAlert).not.toBeNull();
    expect(unsetAlert?.textContent).toContain('server.mcp.public_url');
  });
});
