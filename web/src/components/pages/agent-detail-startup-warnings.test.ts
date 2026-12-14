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

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

describe('agent-detail startupWarnings banner (ptone/scion#6858)', () => {
  const origEventSource = globalThis.EventSource;

  beforeEach(async () => {
    class MockEventSource {
      addEventListener(): void {
        // no-op
      }
      removeEventListener(): void {
        // no-op
      }
      close(): void {
        // no-op
      }
    }
    vi.stubGlobal('EventSource', MockEventSource);
    await import('./agent-detail.js');
  });

  afterEach(() => {
    vi.restoreAllMocks();
    if (origEventSource) {
      vi.stubGlobal('EventSource', origEventSource);
    } else {
      vi.unstubAllGlobals();
    }
    document.body.innerHTML = '';
  });

  async function mountAgentDetail(
    startupWarnings?: string[]
  ): Promise<HTMLElement & { updateComplete: Promise<boolean> }> {
    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
      if (url.endsWith('/api/v1/agents/agent-1')) {
        return Promise.resolve(
          jsonResponse({
            id: 'agent-1',
            name: 'test-agent',
            slug: 'test-agent',
            projectId: 'proj-1',
            project: 'Test Project',
            template: 'claude',
            phase: 'running',
            reportedRuntime: {
              imageVersion: 'v0.11.0',
              sciontoolVersion: 'v0.12.0',
            },
            ...(startupWarnings !== undefined ? { startupWarnings } : {}),
          })
        );
      }
      return Promise.resolve(jsonResponse({ error: 'not found' }, 404));
    });

    const el = document.createElement('scion-page-agent-detail') as HTMLElement & {
      agentId: string;
      updateComplete: Promise<boolean>;
    };
    el.agentId = 'agent-1';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('sl-tab-group')).not.toBeNull();
    });
    await el.updateComplete;
    return el;
  }

  it('renders a warning banner listing every startup warning when non-empty', async () => {
    const warnings = [
      'Broker did not advertise git-token-remote and SCION_GIT_TOKEN_REMOTE is unset; preserved existing git credential config',
      'Git credential helper cleared: no authorized git token remote for this workspace',
    ];
    const el = await mountAgentDetail(warnings);
    const banner = el.shadowRoot?.querySelector('[data-testid="startup-warnings-banner"]');
    expect(banner).not.toBeNull();
    expect(banner?.textContent).toContain('Startup Warnings (2)');
    const items = Array.from(banner?.querySelectorAll('li') ?? []).map((li) => li.textContent);
    expect(items).toEqual(warnings);
  });

  it('renders singular title for a single startup warning', async () => {
    const el = await mountAgentDetail(['Preserved existing git credential config']);
    const banner = el.shadowRoot?.querySelector('[data-testid="startup-warnings-banner"]');
    expect(banner).not.toBeNull();
    expect(banner?.textContent).toContain('Startup Warning');
    expect(banner?.textContent).not.toContain('Startup Warnings');
  });

  it('omits the banner when startupWarnings is absent', async () => {
    const el = await mountAgentDetail(undefined);
    expect(el.shadowRoot?.querySelector('[data-testid="startup-warnings-banner"]')).toBeNull();
  });

  it('omits the banner when startupWarnings is empty', async () => {
    const el = await mountAgentDetail([]);
    expect(el.shadowRoot?.querySelector('[data-testid="startup-warnings-banner"]')).toBeNull();
  });
});
