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
import {
  MCP_OAUTH_FLAG,
  MCP_SERVER_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';

type ConfigHost = HTMLElement & {
  updateComplete: Promise<unknown>;
  populateForm(data: Record<string, unknown>): void;
  buildLayer1Payload(): Record<string, unknown>;
  buildSavePayload(): Record<string, unknown>;
  settingsTier: 'db' | 'file';
  layer0Editable: boolean;
  loading: boolean;
  activeTab: string;
  layer1Baseline: Record<string, unknown> | null;
  sectionKoanfPaths: Record<string, string[]> | null;
  loadedRevisions: Record<string, number>;
};

const MCP_KOANF_PATHS = [
  'server.mcp.enabled',
  'server.mcp.path',
  'server.mcp.public_url',
  'server.mcp.allowed_origins',
  'server.mcp.max_streams_per_principal',
  'server.mcp.stream_wait',
  'server.mcp.oauth',
  'server.mcp.oauth.static_clients',
];

describe('admin server config MCP section', () => {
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
    document.body.innerHTML = '';
    delete window.__SCION_FEATURES__;
    resetServerFlagStateForTests();
    vi.restoreAllMocks();
  });

  async function mount(
    mcp: Record<string, unknown> = {},
    opts: { layer0Editable?: boolean; revisions?: Record<string, number> } = {}
  ): Promise<ConfigHost> {
    const el = document.createElement('scion-page-admin-server-config') as ConfigHost;
    document.body.appendChild(el);
    // Let connectedCallback's initial loadConfig() settle before populating test state.
    await new Promise((r) => setTimeout(r, 0));
    el.loading = false;
    el.activeTab = 'general';
    el.settingsTier = 'db';
    el.layer0Editable = opts.layer0Editable ?? false;
    el.populateForm({
      settings_tier: 'db',
      layer0_editable: opts.layer0Editable ?? false,
      server: { mcp },
    });
    el.sectionKoanfPaths = { mcp: MCP_KOANF_PATHS };
    el.layer1Baseline = el.buildLayer1Payload();
    el.loadedRevisions = opts.revisions ?? { mcp: 3 };
    await el.updateComplete;
    return el;
  }

  it('shows disabled state and where to enable it when hub.mcp_server is disabled', async () => {
    setFeatureFlag(MCP_SERVER_FLAG, false);
    setFeatureFlag(MCP_OAUTH_FLAG, false);
    const el = await mount({ enabled: true, public_url: 'https://mcp.example.com' });
    const section = el.shadowRoot!.querySelector('[data-section-id="hub.mcp"]');
    expect(section).not.toBeNull();
    const summary = section!.querySelector('[data-mcp-status-summary]');
    expect(summary).not.toBeNull();
    expect(summary!.textContent).toContain('MCP Server: Disabled');
    expect(summary!.textContent).toContain('hub.mcp_server');
    const expLink = summary!.querySelector('a[href="/admin/operations-settings"]');
    expect(expLink).not.toBeNull();
    // Listener edit controls stay hidden while the experiment is disabled.
    expect(section!.querySelector('[data-mcp-field="enabled"]')).toBeNull();
    expect(section!.querySelector('[data-mcp-oauth-static-clients]')).toBeNull();
  });

  it('shows MCP listener settings and clear enabled badges when hub.mcp_server is on and gates static clients on hub.mcp_oauth', async () => {
    setFeatureFlag(MCP_SERVER_FLAG, true);
    setFeatureFlag(MCP_OAUTH_FLAG, false);
    const el = await mount({
      enabled: true,
      host: '127.0.0.1',
      port: 9821,
      path: '/mcp',
      public_url: 'https://mcp.example.com',
    });

    const section = el.shadowRoot!.querySelector('[data-section-id="hub.mcp"]');
    expect(section).not.toBeNull();
    const summary = section!.querySelector('[data-mcp-status-summary]');
    expect(summary!.textContent).toContain('MCP Server: Enabled');
    expect(summary!.textContent).toContain('Embedded listener: Enabled');
    expect(summary!.textContent).toContain('OAuth 2.1: Disabled');
    expect(section!.querySelector('[data-mcp-oauth-static-clients]')).toBeNull();

    // Layer-0 host/port render as read-only values on hosted hubs (no editable sl-input).
    expect(section!.querySelector('[data-mcp-field="host"]')).toBeNull();
    expect(section!.querySelector('[data-mcp-field="port"]')).toBeNull();
    expect(section!.textContent).toContain('127.0.0.1');
    expect(section!.textContent).toContain('9821');

    // Enabling hub.mcp_oauth reveals the static clients sub-section and updates the badge.
    setFeatureFlag(MCP_OAUTH_FLAG, true);
    await el.updateComplete;
    expect(section!.querySelector('[data-mcp-oauth-static-clients]')).not.toBeNull();
    expect(summary!.textContent).toContain('OAuth 2.1: Enabled');
  });

  it('edits listener fields and static clients and builds the expected PUT payload without hub_endpoint', async () => {
    setFeatureFlag(MCP_SERVER_FLAG, true);
    setFeatureFlag(MCP_OAUTH_FLAG, true);
    const el = await mount({
      enabled: false,
      host: '127.0.0.1',
      port: 9820,
      public_url: '',
      oauth: { static_clients: [] },
    });

    const section = el.shadowRoot!.querySelector('[data-section-id="hub.mcp"]')!;

    // Edit public_url and allowed_origins
    const publicUrlInput = section.querySelector(
      '[data-mcp-field="public_url"]'
    ) as HTMLInputElement;
    publicUrlInput.value = 'https://mcp.example.com';
    publicUrlInput.dispatchEvent(new Event('sl-input'));

    const originsInput = section.querySelector(
      '[data-mcp-field="allowed_origins"]'
    ) as HTMLTextAreaElement;
    originsInput.value = 'https://app.example.com\nhttps://other.example.com';
    originsInput.dispatchEvent(new Event('sl-input'));

    // Add a static client
    const addBtn = section.querySelector('[data-add-mcp-static-client]') as HTMLElement;
    addBtn.click();
    await el.updateComplete;

    const card = section.querySelector('[data-mcp-static-client-card="0"]')!;
    const idInput = card.querySelector('[data-mcp-client-field="client_id"]') as HTMLInputElement;
    idInput.value = 'claude-desktop';
    idInput.dispatchEvent(new Event('sl-input'));

    const nameInput = card.querySelector(
      '[data-mcp-client-field="client_name"]'
    ) as HTMLInputElement;
    nameInput.value = 'Claude Desktop';
    nameInput.dispatchEvent(new Event('sl-input'));

    const redirectInput = card.querySelector(
      '[data-mcp-client-field="redirect_uris"]'
    ) as HTMLTextAreaElement;
    redirectInput.value = 'http://127.0.0.1:8765/callback\nhttps://claude.ai/cb';
    redirectInput.dispatchEvent(new Event('sl-input'));

    const readScope = card.querySelector(
      '[data-mcp-client-scope="mcp:messaging:read"]'
    ) as HTMLInputElement;
    readScope.checked = true;
    readScope.dispatchEvent(new Event('sl-change'));
    const artifactScope = card.querySelector(
      '[data-mcp-client-scope="mcp:artifact:read"]'
    ) as HTMLInputElement;
    artifactScope.checked = true;
    artifactScope.dispatchEvent(new Event('sl-change'));
    const invokeScope = card.querySelector(
      '[data-mcp-client-scope="mcp:artifact:invoke"]'
    ) as HTMLInputElement;
    invokeScope.checked = true;
    invokeScope.dispatchEvent(new Event('sl-change'));
    await el.updateComplete;

    const payload = el.buildSavePayload() as {
      server?: { mcp?: Record<string, unknown> };
      expected_revisions?: Record<string, number>;
    };

    expect(payload.expected_revisions).toEqual({ mcp: 3 });
    expect(payload.server?.mcp).toEqual({
      public_url: 'https://mcp.example.com',
      allowed_origins: ['https://app.example.com', 'https://other.example.com'],
      oauth: {
        static_clients: [
          {
            client_id: 'claude-desktop',
            client_name: 'Claude Desktop',
            redirect_uris: ['http://127.0.0.1:8765/callback', 'https://claude.ai/cb'],
            allowed_scopes: ['mcp:messaging:read', 'mcp:artifact:read', 'mcp:artifact:invoke'],
          },
        ],
      },
    });
    expect(payload.server?.mcp).not.toHaveProperty('hub_endpoint');
    expect(payload.server?.mcp).not.toHaveProperty('host');
    expect(payload.server?.mcp).not.toHaveProperty('port');
  });

  it('omits server.mcp from payload when untouched', async () => {
    setFeatureFlag(MCP_SERVER_FLAG, true);
    setFeatureFlag(MCP_OAUTH_FLAG, true);
    const el = await mount({
      enabled: true,
      public_url: 'https://mcp.example.com',
      oauth: {
        static_clients: [
          {
            client_id: 'existing',
            redirect_uris: ['https://app.example.com/cb'],
          },
        ],
      },
    });

    const payload = el.buildSavePayload() as { server?: { mcp?: unknown } };
    expect(payload.server?.mcp).toBeUndefined();
  });
});
