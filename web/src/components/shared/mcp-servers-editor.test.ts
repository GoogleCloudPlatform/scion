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

import { describe, it, expect, beforeAll, afterEach } from 'vitest';
import type { AgentMCPServerConfig } from '../../shared/types.js';
import type { MCPServersChangeDetail, ScionMcpServersEditor } from './mcp-servers-editor.js';
import {
  isValidMCPServerName,
  serversToDraftRows,
  draftRowsToServers,
  validateMCPServerRows,
} from './mcp-servers-editor.js';

describe('scion-mcp-servers-editor', () => {
  beforeAll(async () => {
    await import('./mcp-servers-editor.js');
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  async function mount(
    props: Partial<
      Pick<
        ScionMcpServersEditor,
        'servers' | 'disabled' | 'readOnly' | 'envVisible' | 'mcpCapabilities'
      >
    > = {}
  ): Promise<ScionMcpServersEditor> {
    const el = document.createElement('scion-mcp-servers-editor') as ScionMcpServersEditor;
    Object.assign(el, props);
    document.body.appendChild(el);
    await el.updateComplete;
    return el;
  }

  it('validates MCP server names identically to Go api.isValidMCPName', () => {
    expect(isValidMCPServerName('github-mcp')).toBe(true);
    expect(isValidMCPServerName('chrome_devtools')).toBe(true);
    expect(isValidMCPServerName('a')).toBe(true);
    expect(isValidMCPServerName('')).toBe(false);
    expect(isValidMCPServerName('-leading')).toBe(false);
    expect(isValidMCPServerName('trailing-')).toBe(false);
    expect(isValidMCPServerName('_leading')).toBe(false);
    expect(isValidMCPServerName('with space')).toBe(false);
    expect(isValidMCPServerName('with.dot')).toBe(false);
  });

  it('renders empty state and adds a new stdio server row on click', async () => {
    const el = await mount({ servers: {} });
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-empty-state"]')).not.toBeNull();

    let lastEvent: MCPServersChangeDetail | null = null;
    el.addEventListener('mcp-servers-change', (e) => {
      lastEvent = (e as CustomEvent<MCPServersChangeDetail>).detail;
    });

    const addBtn = el.shadowRoot?.querySelector('[data-testid="mcp-add-server"]') as HTMLElement;
    addBtn.click();
    await el.updateComplete;

    expect(el.shadowRoot?.querySelectorAll('[data-testid="mcp-server-row"]').length).toBe(1);
    expect(lastEvent).not.toBeNull();
    expect(lastEvent!.valid).toBe(false);
    expect(lastEvent!.errors.length).toBeGreaterThan(0);
  });

  it('edits stdio fields, preserves spaces in one-per-line args, and omits empty lines', async () => {
    const el = await mount({
      servers: {
        docs: {
          transport: 'stdio',
          command: 'npx',
          args: ['-y', '@mcp/docs'],
          env: { API_KEY: '${DOCS_KEY}' },
        },
      },
    });

    let lastEvent: MCPServersChangeDetail | null = null;
    el.addEventListener('mcp-servers-change', (e) => {
      lastEvent = (e as CustomEvent<MCPServersChangeDetail>).detail;
    });

    const argsInput = el.shadowRoot?.querySelector('[data-field="args"]') as HTMLElement & {
      value: string;
    };
    expect(argsInput.value).toBe('-y\n@mcp/docs');

    argsInput.value = '-y\n\n--title\nhello world\n';
    argsInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(lastEvent!.valid).toBe(true);
    expect(lastEvent!.servers.docs.args).toEqual(['-y', '--title', 'hello world']);
    expect(lastEvent!.servers.docs.url).toBeUndefined();
    expect(lastEvent!.servers.docs.headers).toBeUndefined();
  });

  it('toggles enable/disable and maps to disabled:true only when disabled', async () => {
    const el = await mount({
      servers: {
        docs: { transport: 'stdio', command: 'npx' },
      },
    });

    let lastEvent: MCPServersChangeDetail | null = null;
    el.addEventListener('mcp-servers-change', (e) => {
      lastEvent = (e as CustomEvent<MCPServersChangeDetail>).detail;
    });

    const sw = el.shadowRoot?.querySelector('[data-field="enabled"]') as HTMLElement & {
      checked: boolean;
    };
    expect(sw.checked).toBe(true);

    sw.checked = false;
    sw.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(lastEvent!.valid).toBe(true);
    expect(lastEvent!.servers.docs.disabled).toBe(true);
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-disabled-badge"]')).not.toBeNull();

    sw.checked = true;
    sw.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(lastEvent!.servers.docs.disabled).toBeUndefined();
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-disabled-badge"]')).toBeNull();
  });

  it('strips cross-transport fields when switching between stdio and streamable-http', async () => {
    const el = await mount({
      servers: {
        api: {
          transport: 'stdio',
          command: 'npx',
          args: ['-y', 'api-mcp'],
          env: { TOKEN: 'x' },
        },
      },
    });

    let lastEvent: MCPServersChangeDetail | null = null;
    el.addEventListener('mcp-servers-change', (e) => {
      lastEvent = (e as CustomEvent<MCPServersChangeDetail>).detail;
    });

    const transportSelect = el.shadowRoot?.querySelector(
      '[data-field="transport"]'
    ) as HTMLElement & { value: string };
    transportSelect.value = 'streamable-http';
    transportSelect.dispatchEvent(new CustomEvent('sl-change', { bubbles: true, composed: true }));
    await el.updateComplete;

    // Missing URL is invalid until URL is filled.
    expect(lastEvent!.valid).toBe(false);
    expect(lastEvent!.servers.api.command).toBeUndefined();
    expect(lastEvent!.servers.api.args).toBeUndefined();
    expect(lastEvent!.servers.api.env).toBeUndefined();

    const urlInput = el.shadowRoot?.querySelector('[data-field="url"]') as HTMLElement & {
      value: string;
    };
    urlInput.value = 'https://mcp.example.com/mcp';
    urlInput.dispatchEvent(new CustomEvent('sl-input', { bubbles: true, composed: true }));
    await el.updateComplete;

    expect(lastEvent!.valid).toBe(true);
    expect(lastEvent!.servers.api).toEqual({
      transport: 'streamable-http',
      url: 'https://mcp.example.com/mcp',
    });
  });

  it('detects duplicate server names and missing required fields', () => {
    const rows = serversToDraftRows({
      a: { transport: 'stdio', command: 'cmd-a' },
      b: { transport: 'sse', url: '' },
    });
    rows[1].name = 'a';
    const { errors } = validateMCPServerRows(rows);
    expect(errors.some((e) => e.includes('Duplicate server name'))).toBe(true);
    expect(errors.some((e) => e.includes('URL is required'))).toBe(true);

    const emitted: Record<string, AgentMCPServerConfig> = draftRowsToServers([
      {
        id: '1',
        name: 'valid-http',
        enabled: false,
        transport: 'streamable-http',
        command: 'ignored',
        argsText: 'ignored',
        url: 'https://example.com/mcp',
        env: [{ key: 'IGNORED', value: '1' }],
        headers: [{ key: 'Authorization', value: 'Bearer ${TOK}' }],
        scope: 'project',
      },
    ]);
    expect(emitted['valid-http']).toEqual({
      transport: 'streamable-http',
      url: 'https://example.com/mcp',
      headers: { Authorization: 'Bearer ${TOK}' },
      scope: 'project',
      disabled: true,
    });
  });

  it('renders read-only banner and hides env/headers when envVisible is false', async () => {
    const el = await mount({
      envVisible: false,
      servers: {
        local: { transport: 'stdio', command: 'npx' },
        remote: { transport: 'sse', url: 'https://example.com/sse' },
      },
    });

    expect(el.shadowRoot?.querySelector('[data-testid="mcp-readonly-hidden-env"]')).not.toBeNull();
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-add-server"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-remove-server"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-env-hidden"]')).not.toBeNull();
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-headers-hidden"]')).not.toBeNull();
  });

  it('shows transport and project_scope capability warnings when unsupported', async () => {
    const el = await mount({
      servers: {
        remote: {
          transport: 'sse',
          url: 'https://example.com/sse',
          scope: 'project',
        },
      },
      mcpCapabilities: {
        stdio: { support: 'yes' },
        sse: { support: 'no', reason: 'SSE is not supported by this harness.' },
        streamable_http: { support: 'yes' },
        project_scope: { support: 'no', reason: 'Project scope falls back to global.' },
      },
    });

    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-transport-cap-warning"]')?.textContent
    ).toContain('SSE is not supported by this harness.');
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-scope-cap-warning"]')?.textContent
    ).toContain('Project scope falls back to global.');
  });
});
