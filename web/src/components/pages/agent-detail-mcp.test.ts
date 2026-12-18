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

import { describe, it, expect, beforeAll, vi } from 'vitest';
import { render, type TemplateResult } from 'lit';
import type { Agent, AgentInlineConfig } from '../../shared/types.js';

vi.mock('../../client/main.js', () => import('../../client/__fixtures__/main-stub.js'));
vi.mock('../../client/api.js', () => ({
  apiFetch: vi.fn(),
  extractApiError: (): Promise<string> => Promise.resolve('error'),
}));

type MCPCardHost = {
  agentId: string;
  renderMCPServersCard(agent: Agent, inline: AgentInlineConfig | undefined): TemplateResult;
};

function makeAgent(actions: string[]): Agent {
  return {
    id: 'agent-1',
    name: 'worker',
    template: 'claude',
    phase: 'running',
    projectId: 'proj-1',
    created: '2026-01-01T00:00:00Z',
    updated: '2026-01-01T00:00:00Z',
    _capabilities: { actions },
  } as Agent;
}

function renderCard(agent: Agent, inline: AgentInlineConfig | undefined): HTMLElement {
  const el = document.createElement('scion-page-agent-detail') as unknown as MCPCardHost;
  el.agentId = agent.id;
  const host = document.createElement('div');
  render(el.renderMCPServersCard(agent, inline), host);
  return host;
}

describe('agent-detail MCP Servers card', () => {
  beforeAll(async () => {
    await import('./agent-detail.js');
  });

  it('renders empty state and Edit link when user has update capability', () => {
    const host = renderCard(makeAgent(['update', 'attach']), {});
    expect(host.querySelector('[data-testid="mcp-servers-empty"]')?.textContent).toContain(
      'No agent-level MCP servers configured.'
    );
    const editLink = host.querySelector('[data-testid="mcp-servers-edit-link"]');
    expect(editLink?.getAttribute('href')).toBe('/agents/agent-1/edit');
  });

  it('renders enabled/disabled rows, stdio and http fields, and plaintext env/headers for attach viewers', () => {
    const host = renderCard(makeAgent(['update', 'attach']), {
      mcp_servers: {
        'local-docs': {
          transport: 'stdio',
          command: 'npx',
          args: ['-y', '@mcp/docs'],
          env: { DOCS_TOKEN: 'secret-val' },
          scope: 'project',
        },
        'remote-api': {
          transport: 'streamable-http',
          url: 'https://mcp.example.com/mcp',
          headers: { Authorization: 'Bearer tok-123' },
          disabled: true,
        },
      },
    });

    const rows = host.querySelectorAll('[data-testid="mcp-detail-server"]');
    expect(rows.length).toBe(2);

    const local = host.querySelector('[data-server-name="local-docs"]')!;
    expect(local.textContent).toContain('Enabled');
    expect(local.textContent).toContain('stdio');
    expect(local.textContent).toContain('project');
    expect(local.textContent).toContain('npx -y @mcp/docs');
    expect(local.querySelector('[data-testid="mcp-detail-env"]')?.textContent).toContain(
      'DOCS_TOKEN=secret-val'
    );

    const remote = host.querySelector('[data-server-name="remote-api"]')!;
    expect(remote.classList.contains('is-disabled')).toBe(true);
    expect(remote.textContent).toContain('Disabled');
    expect(remote.textContent).toContain('streamable-http');
    expect(remote.textContent).toContain('https://mcp.example.com/mcp');
    expect(remote.querySelector('[data-testid="mcp-detail-headers"]')?.textContent).toContain(
      'Authorization: Bearer tok-123'
    );
  });

  it('hides env and headers values with a notice for viewers without attach permission', () => {
    const host = renderCard(makeAgent(['update']), {
      mcp_servers: {
        'local-docs': {
          transport: 'stdio',
          command: 'npx',
        },
        'remote-api': {
          transport: 'sse',
          url: 'https://mcp.example.com/sse',
        },
      },
    });

    expect(host.querySelector('[data-testid="mcp-detail-env"]')).toBeNull();
    expect(host.querySelector('[data-testid="mcp-detail-headers"]')).toBeNull();
    expect(host.querySelector('[data-testid="mcp-detail-env-hidden"]')?.textContent).toContain(
      'Hidden (requires attach permission)'
    );
    expect(host.querySelector('[data-testid="mcp-detail-headers-hidden"]')?.textContent).toContain(
      'Hidden (requires attach permission)'
    );
  });
});
