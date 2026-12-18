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

// @vitest-environment happy-dom

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { chatDraftStorageKey } from '../../client/chat-drafts.js';
import { browserPath, stripBasePath } from '../../client/navigation.js';
import {
  mcpAuthHref,
  type McpAuthAttempt,
  type McpAuthErrorCode,
  type McpAuthServerInfo,
} from '../../client/mcp-auth.js';
import { stateManager } from '../../client/state.js';
import {
  MCP_CLIENT_AUTH_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';
import './agent-mcp-auth.js';
import type { ScionPageAgentMcpAuth } from './agent-mcp-auth.js';

function requestUrl(input: RequestInfo | URL): string {
  if (typeof input === 'string') return input;
  if (input instanceof URL) return input.toString();
  return input.url;
}

function bodyAsString(body: BodyInit | null | undefined): string {
  return typeof body === 'string' ? body : '';
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const TEST_AGENT = {
  id: 'agent-123',
  name: 'Claude Probe',
  slug: 'claude-probe',
  projectId: 'proj-1',
  template: 'claude',
  phase: 'running',
  appliedConfig: {
    inlineConfig: {
      mcp_servers: {
        'auth-probe': {
          transport: 'streamable-http',
          url: 'https://probe.example/mcp',
        },
      },
    },
  },
};

const TEST_SERVERS: McpAuthServerInfo[] = [
  {
    name: 'auth-probe',
    transport: 'streamable-http',
    url: 'https://probe.example/mcp',
    scope: 'global',
    source: 'inline',
    eligible: true,
    callback_port: 0,
  },
];

function makeAttempt(overrides: Partial<McpAuthAttempt> = {}): McpAuthAttempt {
  return {
    id: 'attempt-abc',
    agent_id: 'agent-123',
    server_name: 'auth-probe',
    state: 'starting',
    version: 1,
    expires_at: new Date(Date.now() + 300_000).toISOString(),
    callback_port: 0,
    can_check: false,
    ...overrides,
  };
}

async function flush(el: ScionPageAgentMcpAuth): Promise<void> {
  await el.updateComplete;
  await Promise.resolve();
  await el.updateComplete;
}

describe('scion-page-agent-mcp-auth', () => {
  let el: ScionPageAgentMcpAuth;

  beforeEach(() => {
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    sessionStorage.clear();
    localStorage.clear();
    stateManager.setCurrentUserId('');
    window.history.replaceState({}, '', '/agents/agent-123/mcp-auth');
  });

  afterEach(() => {
    el?.remove();
    vi.useRealTimers();
    vi.unstubAllEnvs();
    vi.restoreAllMocks();
    resetServerFlagStateForTests();
    delete window.__SCION_FEATURES__;
    sessionStorage.clear();
    localStorage.clear();
    stateManager.setCurrentUserId('');
    window.history.replaceState({}, '', '/');
  });

  it('renders 404 when hub.mcp_client_auth experiment is disabled', async () => {
    setFeatureFlag(MCP_CLIENT_AUTH_FLAG, false);
    const fetchSpy = vi.spyOn(globalThis, 'fetch');

    el = document.createElement('scion-page-agent-mcp-auth') as ScionPageAgentMcpAuth;
    el.agentId = 'agent-123';
    document.body.appendChild(el);
    await flush(el);

    expect(el.shadowRoot?.querySelector('scion-page-404')).not.toBeNull();
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('shows server summary, Unknown destination/scope, and dynamic tunnel explanation before starting (no hardcoded 18541)', async () => {
    setFeatureFlag(MCP_CLIENT_AUTH_FLAG, true);
    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = requestUrl(input);
      if (url === '/api/v1/agents/agent-123') return Promise.resolve(jsonResponse(TEST_AGENT));
      if (url === '/api/v1/agents/agent-123/mcp-auth/servers') {
        return Promise.resolve(jsonResponse({ servers: TEST_SERVERS }));
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts?server_name=auth-probe') {
        return Promise.resolve(jsonResponse({ attempts: [] }));
      }
      return Promise.reject(new Error(`Unexpected fetch: ${url}`));
    });

    el = document.createElement('scion-page-agent-mcp-auth') as ScionPageAgentMcpAuth;
    el.agentId = 'agent-123';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="mcp-auth-review-summary"]')
      ).not.toBeNull();
    });

    const text = el.shadowRoot?.textContent ?? '';
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-server-name"]')?.textContent?.trim()
    ).toBe('auth-probe');
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-server-url"]')?.textContent?.trim()
    ).toBe('https://probe.example/mcp');
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-agent-label"]')?.textContent?.trim()
    ).toBe('Claude Probe (claude-probe)');
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-destination"]')?.textContent?.trim()
    ).toBe('Unknown');
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-scope"]')?.textContent?.trim()
    ).toBe('Unknown');

    // Dynamic callback port: must not display hardcoded 18541 before Connect.
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-tunnel-command"]')).toBeNull();
    expect(
      el.shadowRoot
        ?.querySelector('[data-testid="mcp-auth-tunnel-prereq"]')
        ?.getAttribute('data-mode')
    ).toBe('dynamic');
    expect(text).not.toContain('18541');
    expect(text).toContain('local Scion CLI');
  });

  it('runs full login -> ephemeral tunnel port -> open link (noopener,noreferrer, never stored) -> authorized -> check -> ready -> stale flow', async () => {
    vi.useFakeTimers();
    const baseTime = Date.parse('2026-11-29T18:00:00.000Z');
    vi.setSystemTime(baseTime);

    setFeatureFlag(MCP_CLIENT_AUTH_FLAG, true);
    const expiresAt = new Date(baseTime + 10_000).toISOString();
    const verifiedAt = new Date(baseTime + 4_000).toISOString();
    const secretUrl =
      'https://as.example/auth/authorize?state=super-secret-state&code_challenge=xyz';

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = requestUrl(input);
      if (url === '/api/v1/agents/agent-123') {
        return Promise.resolve(jsonResponse(TEST_AGENT));
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/servers') {
        return Promise.resolve(jsonResponse({ servers: TEST_SERVERS }));
      }
      if (
        url === '/api/v1/agents/agent-123/mcp-auth/attempts?server_name=auth-probe' &&
        (!init?.method || init.method === 'GET')
      ) {
        return Promise.resolve(jsonResponse({ attempts: [] }));
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts' && init?.method === 'POST') {
        const body = JSON.parse(bodyAsString(init.body)) as { mode: string };
        if (body.mode === 'login') {
          return Promise.resolve(
            jsonResponse(makeAttempt({ state: 'starting', version: 1, expires_at: expiresAt }), 201)
          );
        }
        return Promise.resolve(
          jsonResponse(
            makeAttempt({
              id: 'attempt-recheck',
              state: 'checking',
              version: 1,
              expires_at: expiresAt,
            }),
            201
          )
        );
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts/attempt-abc') {
        // Poll 1 -> awaiting_authorization (ephemeral port 54321), Poll 2 -> authorized, Poll 3 -> ready
        const pollCount = fetchSpy.mock.calls.filter(
          ([u]) => requestUrl(u) === '/api/v1/agents/agent-123/mcp-auth/attempts/attempt-abc'
        ).length;
        if (pollCount === 1) {
          return Promise.resolve(
            jsonResponse(
              makeAttempt({
                state: 'awaiting_authorization',
                version: 2,
                callback_port: 54321,
                expires_at: expiresAt,
              })
            )
          );
        }
        if (pollCount === 2) {
          return Promise.resolve(
            jsonResponse(
              makeAttempt({
                state: 'authorized',
                version: 3,
                callback_port: 54321,
                can_check: true,
                expires_at: expiresAt,
              })
            )
          );
        }
        return Promise.resolve(
          jsonResponse(
            makeAttempt({
              state: 'ready',
              version: 5,
              callback_port: 54321,
              can_check: false,
              verified_at: verifiedAt,
              expires_at: expiresAt,
            })
          )
        );
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts/attempt-abc/authorization-link') {
        return Promise.resolve(
          jsonResponse({
            url: secretUrl,
            expires_at: expiresAt,
            auth_host: 'as.example',
            requested_scope: 'probe:read',
          })
        );
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts/attempt-abc/check') {
        return Promise.resolve(
          jsonResponse(
            makeAttempt({ state: 'checking', version: 4, can_check: false, expires_at: expiresAt }),
            202
          )
        );
      }
      return Promise.reject(new Error(`Unexpected fetch: ${url}`));
    });

    // Per the HTML spec, `window.open(..., 'noopener,noreferrer')` always returns null even on success.
    const openSpy = vi.spyOn(window, 'open').mockReturnValue(null);

    el = document.createElement('scion-page-agent-mcp-auth') as ScionPageAgentMcpAuth;
    el.agentId = 'agent-123';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-connect-btn"]')).not.toBeNull();
    });

    // 1. Click Connect -> POST /attempts (mode: login)
    (el.shadowRoot?.querySelector('[data-testid="mcp-auth-connect-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="mcp-auth-state-starting"]')
      ).not.toBeNull();
    });

    // 2. Advance 2s poll -> awaiting_authorization with live ephemeral callback port 54321
    await vi.advanceTimersByTimeAsync(2000);
    await flush(el);
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-state-awaiting"]')).not.toBeNull();
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-tunnel-command"] code')?.textContent
    ).toBe('scion tunnel claude-probe --port 54321 --local-port 54321');

    // 3. Click Open authorization -> POST /authorization-link -> window.open with noopener,noreferrer
    (el.shadowRoot?.querySelector('[data-testid="mcp-auth-open-link-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(openSpy).toHaveBeenCalledWith(secretUrl, '_blank', 'noopener,noreferrer');
    });
    await flush(el);

    // Must NOT show a popup-blocked banner when `window.open` returns null under `noopener,noreferrer`.
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-popup-blocked"]')).toBeNull();
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-waiting-callback"]')
    ).not.toBeNull();
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-open-link-btn"]')?.textContent?.trim()
    ).toContain('Open link again');

    // Safe metadata is displayed; raw secret URL is NEVER present in DOM or serialized state.
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-destination"]')?.textContent?.trim()
    ).toBe('as.example');
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-scope"]')?.textContent?.trim()
    ).toBe('probe:read');
    expect(el.shadowRoot?.innerHTML).not.toContain('super-secret-state');
    expect(el.shadowRoot?.innerHTML).not.toContain('code_challenge');

    // 4. Advance 2s poll -> authorized (NOT ready!)
    await vi.advanceTimersByTimeAsync(2000);
    await flush(el);
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-state-authorized"]')
    ).not.toBeNull();
    expect(el.shadowRoot?.textContent).toContain(
      'Account connected; check connection to verify access.'
    );
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-state-ready"]')).toBeNull();

    // 5. Click Check connection -> POST /check -> checking -> poll -> ready
    (el.shadowRoot?.querySelector('[data-testid="mcp-auth-check-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="mcp-auth-state-checking"]')
      ).not.toBeNull();
    });

    await vi.advanceTimersByTimeAsync(2000);
    await flush(el);
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-state-ready"]')).not.toBeNull();
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-verified-at"]')).not.toBeNull();

    // 6. Advance past expires_at -> reverts to "Previously verified; check again"
    await vi.advanceTimersByTimeAsync(10_000);
    await flush(el);
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-state-stale-ready"]')
    ).not.toBeNull();
    expect(el.shadowRoot?.textContent).toContain('Previously verified; check again');

    // 7. Click Check connection again -> POST /attempts with mode: "check"
    (
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-check-again-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      const checkCreateCall = fetchSpy.mock.calls.find(
        ([u, i]) =>
          requestUrl(u) === '/api/v1/agents/agent-123/mcp-auth/attempts' &&
          i?.method === 'POST' &&
          (JSON.parse(bodyAsString(i.body)) as { mode?: string }).mode === 'check'
      );
      expect(checkCreateCall).toBeDefined();
    });
  });

  it('cancels an active attempt with expected_version', async () => {
    setFeatureFlag(MCP_CLIENT_AUTH_FLAG, true);
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = requestUrl(input);
      if (url === '/api/v1/agents/agent-123') return Promise.resolve(jsonResponse(TEST_AGENT));
      if (url === '/api/v1/agents/agent-123/mcp-auth/servers') {
        return Promise.resolve(jsonResponse({ servers: TEST_SERVERS }));
      }
      if (
        url === '/api/v1/agents/agent-123/mcp-auth/attempts?server_name=auth-probe' &&
        (!init?.method || init.method === 'GET')
      ) {
        return Promise.resolve(jsonResponse({ attempts: [] }));
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts' && init?.method === 'POST') {
        return Promise.resolve(
          jsonResponse(makeAttempt({ state: 'awaiting_authorization', version: 2 }), 201)
        );
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts/attempt-abc/cancel') {
        return Promise.resolve(
          jsonResponse(makeAttempt({ state: 'cancelled', version: 3, error_code: 'cancelled' }))
        );
      }
      return Promise.resolve(
        jsonResponse(makeAttempt({ state: 'awaiting_authorization', version: 2 }))
      );
    });

    el = document.createElement('scion-page-agent-mcp-auth') as ScionPageAgentMcpAuth;
    el.agentId = 'agent-123';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-connect-btn"]')).not.toBeNull();
    });

    (el.shadowRoot?.querySelector('[data-testid="mcp-auth-connect-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-cancel-btn"]')).not.toBeNull();
    });

    (el.shadowRoot?.querySelector('[data-testid="mcp-auth-cancel-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="mcp-auth-error-code"]')?.textContent?.trim()
      ).toBe('cancelled');
    });

    const cancelCall = fetchSpy.mock.calls.find(([u]) =>
      requestUrl(u).endsWith('/attempts/attempt-abc/cancel')
    );
    expect(cancelCall).toBeDefined();
    expect(JSON.parse(bodyAsString(cancelCall?.[1]?.body))).toEqual({ expected_version: 2 });
  });

  it.each<McpAuthErrorCode>([
    'unsupported_client',
    'unsupported_runtime',
    'configuration_mismatch',
    'login_required',
    'busy',
    'url_parse_failed',
    'login_failed',
    'expired',
    'cancelled',
    'placement_changed',
    'permission_revoked',
    'session_lost',
    'verification_failed',
  ])('renders bounded error code %s clearly', async (errorCode) => {
    setFeatureFlag(MCP_CLIENT_AUTH_FLAG, true);
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = requestUrl(input);
      if (url === '/api/v1/agents/agent-123') return Promise.resolve(jsonResponse(TEST_AGENT));
      if (url === '/api/v1/agents/agent-123/mcp-auth/servers') {
        return Promise.resolve(jsonResponse({ servers: TEST_SERVERS }));
      }
      if (
        url === '/api/v1/agents/agent-123/mcp-auth/attempts?server_name=auth-probe' &&
        (!init?.method || init.method === 'GET')
      ) {
        return Promise.resolve(jsonResponse({ attempts: [] }));
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts' && init?.method === 'POST') {
        const state =
          errorCode === 'verification_failed'
            ? 'verification_failed'
            : errorCode === 'expired'
              ? 'expired'
              : errorCode === 'cancelled'
                ? 'cancelled'
                : 'failed';
        return Promise.resolve(
          jsonResponse(
            makeAttempt({
              state,
              version: 2,
              error_code: errorCode,
              can_check: errorCode === 'verification_failed',
            }),
            201
          )
        );
      }
      return Promise.reject(new Error(`Unexpected fetch: ${url}`));
    });

    el = document.createElement('scion-page-agent-mcp-auth') as ScionPageAgentMcpAuth;
    el.agentId = 'agent-123';
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-connect-btn"]')).not.toBeNull();
    });

    (el.shadowRoot?.querySelector('[data-testid="mcp-auth-connect-btn"]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot?.textContent).toContain(errorCode);
    });
  });

  it('restores creator-owned current attempt on reload via GET /attempts without starting a second login', async () => {
    setFeatureFlag(MCP_CLIENT_AUTH_FLAG, true);

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = requestUrl(input);
      if (url === '/api/v1/agents/agent-123') return Promise.resolve(jsonResponse(TEST_AGENT));
      if (url === '/api/v1/agents/agent-123/mcp-auth/servers') {
        return Promise.resolve(jsonResponse({ servers: TEST_SERVERS }));
      }
      if (
        url === '/api/v1/agents/agent-123/mcp-auth/attempts?server_name=auth-probe' &&
        (!init?.method || init.method === 'GET')
      ) {
        return Promise.resolve(
          jsonResponse({
            attempts: [
              makeAttempt({
                id: 'attempt-restored',
                state: 'awaiting_authorization',
                version: 3,
              }),
              makeAttempt({
                id: 'attempt-older',
                state: 'cancelled',
                version: 2,
                error_code: 'cancelled',
              }),
            ],
          })
        );
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts' && init?.method === 'POST') {
        throw new Error('Reload must never silently start a second login attempt');
      }
      return Promise.reject(new Error(`Unexpected fetch: ${url}`));
    });

    el = document.createElement('scion-page-agent-mcp-auth') as ScionPageAgentMcpAuth;
    el.agentId = 'agent-123';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="mcp-auth-state-awaiting"]')
      ).not.toBeNull();
    });
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-restored-notice"]')).not.toBeNull();
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-cancel-retry-btn"]')
    ).not.toBeNull();

    const postCalls = fetchSpy.mock.calls.filter(
      ([u, i]) =>
        requestUrl(u) === '/api/v1/agents/agent-123/mcp-auth/attempts' && i?.method === 'POST'
    );
    expect(postCalls).toHaveLength(0);
  });

  it('falls back cleanly to idle state when GET /attempts returns empty or 404', async () => {
    setFeatureFlag(MCP_CLIENT_AUTH_FLAG, true);

    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = requestUrl(input);
      if (url === '/api/v1/agents/agent-123') return Promise.resolve(jsonResponse(TEST_AGENT));
      if (url === '/api/v1/agents/agent-123/mcp-auth/servers') {
        return Promise.resolve(jsonResponse({ servers: TEST_SERVERS }));
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts?server_name=auth-probe') {
        return Promise.resolve(
          jsonResponse({ error: { code: 'not_found', message: 'not found' } }, 404)
        );
      }
      return Promise.reject(new Error(`Unexpected fetch: ${url}`));
    });

    el = document.createElement('scion-page-agent-mcp-auth') as ScionPageAgentMcpAuth;
    el.agentId = 'agent-123';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-connect-btn"]')).not.toBeNull();
    });
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-inline-error"]')).toBeNull();
  });

  it('Cancel & retry cancels with CAS version before creating a fresh login attempt', async () => {
    setFeatureFlag(MCP_CLIENT_AUTH_FLAG, true);

    const callOrder: string[] = [];
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = requestUrl(input);
      if (url === '/api/v1/agents/agent-123') return Promise.resolve(jsonResponse(TEST_AGENT));
      if (url === '/api/v1/agents/agent-123/mcp-auth/servers') {
        return Promise.resolve(jsonResponse({ servers: TEST_SERVERS }));
      }
      if (
        url === '/api/v1/agents/agent-123/mcp-auth/attempts?server_name=auth-probe' &&
        (!init?.method || init.method === 'GET')
      ) {
        return Promise.resolve(
          jsonResponse({
            attempts: [
              makeAttempt({ id: 'attempt-old', state: 'awaiting_authorization', version: 4 }),
            ],
          })
        );
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts/attempt-old/cancel') {
        callOrder.push('cancel');
        return Promise.resolve(
          jsonResponse(
            makeAttempt({
              id: 'attempt-old',
              state: 'cancelled',
              version: 5,
              error_code: 'cancelled',
            })
          )
        );
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts' && init?.method === 'POST') {
        callOrder.push('create');
        return Promise.resolve(
          jsonResponse(makeAttempt({ id: 'attempt-new', state: 'starting', version: 1 }), 201)
        );
      }
      return Promise.resolve(jsonResponse(makeAttempt({ id: 'attempt-new', state: 'starting' })));
    });

    el = document.createElement('scion-page-agent-mcp-auth') as ScionPageAgentMcpAuth;
    el.agentId = 'agent-123';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="mcp-auth-cancel-retry-btn"]')
      ).not.toBeNull();
    });

    (
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-cancel-retry-btn"]') as HTMLElement
    ).click();

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="mcp-auth-state-starting"]')
      ).not.toBeNull();
    });

    expect(callOrder).toEqual(['cancel', 'create']);
    const cancelCall = fetchSpy.mock.calls.find(([u]) =>
      requestUrl(u).endsWith('/attempts/attempt-old/cancel')
    );
    expect(JSON.parse(bodyAsString(cancelCall?.[1]?.body))).toEqual({ expected_version: 4 });
  });

  it('Cancel & retry does not start a second login when cancel fails with CAS conflict', async () => {
    setFeatureFlag(MCP_CLIENT_AUTH_FLAG, true);

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = requestUrl(input);
      if (url === '/api/v1/agents/agent-123') return Promise.resolve(jsonResponse(TEST_AGENT));
      if (url === '/api/v1/agents/agent-123/mcp-auth/servers') {
        return Promise.resolve(jsonResponse({ servers: TEST_SERVERS }));
      }
      if (
        url === '/api/v1/agents/agent-123/mcp-auth/attempts?server_name=auth-probe' &&
        (!init?.method || init.method === 'GET')
      ) {
        return Promise.resolve(
          jsonResponse({
            attempts: [
              makeAttempt({ id: 'attempt-old', state: 'awaiting_authorization', version: 2 }),
            ],
          })
        );
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts/attempt-old') {
        return Promise.resolve(
          jsonResponse(
            makeAttempt({
              id: 'attempt-old',
              state: 'authorized',
              version: 3,
              can_check: true,
            })
          )
        );
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts/attempt-old/cancel') {
        return Promise.resolve(
          jsonResponse({ error: { code: 'conflict', message: 'version mismatch' } }, 409)
        );
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts' && init?.method === 'POST') {
        throw new Error('Must not create a second login after cancel conflict');
      }
      return Promise.reject(new Error(`Unexpected fetch: ${url}`));
    });

    el = document.createElement('scion-page-agent-mcp-auth') as ScionPageAgentMcpAuth;
    el.agentId = 'agent-123';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="mcp-auth-cancel-retry-btn"]')
      ).not.toBeNull();
    });

    (
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-cancel-retry-btn"]') as HTMLElement
    ).click();

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="mcp-auth-state-authorized"]')
      ).not.toBeNull();
    });
    const postCalls = fetchSpy.mock.calls.filter(
      ([u, i]) =>
        requestUrl(u) === '/api/v1/agents/agent-123/mcp-auth/attempts' && i?.method === 'POST'
    );
    expect(postCalls).toHaveLength(0);
  });

  it('requires explicit user click on Continue in chat after ready and seeds non-secret draft', async () => {
    setFeatureFlag(MCP_CLIENT_AUTH_FLAG, true);
    const convKey = 'dm:agent:agent-123:user:user-1';
    window.history.replaceState(
      {},
      '',
      `/agents/agent-123/mcp-auth?returnTo=${encodeURIComponent('/chat/dm/dm%3Aagent%3Aagent-123%3Auser%3Auser-1')}&conv=${encodeURIComponent(convKey)}`
    );

    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = requestUrl(input);
      if (url === '/api/v1/agents/agent-123') return Promise.resolve(jsonResponse(TEST_AGENT));
      if (url === '/api/v1/agents/agent-123/mcp-auth/servers') {
        return Promise.resolve(jsonResponse({ servers: TEST_SERVERS }));
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts?server_name=auth-probe') {
        return Promise.resolve(
          jsonResponse({
            attempts: [
              makeAttempt({
                id: 'attempt-ready',
                state: 'ready',
                version: 5,
                verified_at: new Date().toISOString(),
                expires_at: new Date(Date.now() + 300_000).toISOString(),
              }),
            ],
          })
        );
      }
      return Promise.reject(new Error(`Unexpected fetch: ${url}`));
    });

    const navPaths: string[] = [];
    const onNav = (e: Event): void => {
      navPaths.push((e as CustomEvent<{ path: string }>).detail.path);
    };
    document.addEventListener('nav-click', onNav);

    el = document.createElement('scion-page-agent-mcp-auth') as ScionPageAgentMcpAuth;
    el.agentId = 'agent-123';
    document.body.appendChild(el);

    try {
      await vi.waitFor(() => {
        expect(
          el.shadowRoot?.querySelector('[data-testid="mcp-auth-continue-chat-btn"]')
        ).not.toBeNull();
      });

      // Reaching ready MUST NOT auto-seed draft or auto-navigate.
      expect(localStorage.getItem(chatDraftStorageKey(convKey))).toBeNull();
      expect(navPaths).toHaveLength(0);

      // Explicit click seeds non-secret draft and dispatches navigation back to chat.
      (
        el.shadowRoot?.querySelector('[data-testid="mcp-auth-continue-chat-btn"]') as HTMLElement
      ).click();

      const seeded = localStorage.getItem(chatDraftStorageKey(convKey));
      expect(seeded).toBe('MCP server auth-probe is connected and verified. Please continue.');
      expect(seeded).not.toContain('auth_probe');
      expect(seeded).not.toContain('http://');
      expect(seeded).not.toContain('https://');
      expect(navPaths).toEqual(['/chat/dm/dm%3Aagent%3Aagent-123%3Auser%3Auser-1']);
    } finally {
      document.removeEventListener('nav-click', onNav);
    }
  });

  it('displays clear unsupported state for non-creator, non-Claude, and non-Docker agents', async () => {
    setFeatureFlag(MCP_CLIENT_AUTH_FLAG, true);
    stateManager.setCurrentUserId('user-other');

    const nonCreatorAgent = {
      ...TEST_AGENT,
      createdBy: 'user-owner',
      runtime: 'docker',
      resolvedHarness: 'claude',
    };
    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(jsonResponse(nonCreatorAgent));

    el = document.createElement('scion-page-agent-mcp-auth') as ScionPageAgentMcpAuth;
    el.agentId = 'agent-123';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-unsupported"]')).not.toBeNull();
    });
    expect(
      el.shadowRoot
        ?.querySelector('[data-testid="mcp-auth-unsupported"]')
        ?.getAttribute('data-reason')
    ).toBe('non_creator');
    // Tunnel command and Connect button should be hidden for ineligible non-creator users.
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-tunnel-prereq"]')).toBeNull();
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-connect-btn"]')).toBeNull();
  });

  it('surfaces explicit error state on 405 reload failure instead of rendering idle Connect button (R1)', async () => {
    setFeatureFlag(MCP_CLIENT_AUTH_FLAG, true);
    let listCalls = 0;

    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = requestUrl(input);
      if (url === '/api/v1/agents/agent-123') return Promise.resolve(jsonResponse(TEST_AGENT));
      if (url === '/api/v1/agents/agent-123/mcp-auth/servers') {
        return Promise.resolve(jsonResponse({ servers: TEST_SERVERS }));
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts?server_name=auth-probe') {
        listCalls++;
        if (listCalls === 1) {
          return Promise.resolve(new Response('Method Not Allowed', { status: 405 }));
        }
        return Promise.resolve(
          jsonResponse({
            attempts: [
              makeAttempt({
                id: 'attempt-live',
                state: 'awaiting_authorization',
                version: 2,
              }),
            ],
          })
        );
      }
      return Promise.reject(new Error(`Unexpected fetch: ${url}`));
    });

    el = document.createElement('scion-page-agent-mcp-auth') as ScionPageAgentMcpAuth;
    el.agentId = 'agent-123';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="mcp-auth-state-restore-error"]')
      ).not.toBeNull();
    });
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-inline-error"]')).not.toBeNull();
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-inline-error"]')?.textContent
    ).toContain('405');
    // Must NOT render an idle Connect button that would fail with 409.
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-connect-btn"]')).toBeNull();

    // Retrying status check recovers once the endpoint responds 200.
    (
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-retry-restore-btn"]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="mcp-auth-state-awaiting"]')
      ).not.toBeNull();
    });
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-cancel-btn"]')).not.toBeNull();
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-cancel-retry-btn"]')
    ).not.toBeNull();
  });

  it('surfaces explicit error state on non-404 (500) reload failure instead of idle Connect (R1)', async () => {
    setFeatureFlag(MCP_CLIENT_AUTH_FLAG, true);

    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = requestUrl(input);
      if (url === '/api/v1/agents/agent-123') return Promise.resolve(jsonResponse(TEST_AGENT));
      if (url === '/api/v1/agents/agent-123/mcp-auth/servers') {
        return Promise.resolve(jsonResponse({ servers: TEST_SERVERS }));
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts?server_name=auth-probe') {
        return Promise.resolve(
          jsonResponse({ error: { code: 'internal_error', message: 'db unavailable' } }, 500)
        );
      }
      return Promise.reject(new Error(`Unexpected fetch: ${url}`));
    });

    el = document.createElement('scion-page-agent-mcp-auth') as ScionPageAgentMcpAuth;
    el.agentId = 'agent-123';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="mcp-auth-state-restore-error"]')
      ).not.toBeNull();
    });
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-inline-error"]')).not.toBeNull();
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-connect-btn"]')).toBeNull();
  });

  it('recovers from Connect 409 conflict by restoring the active attempt (R1)', async () => {
    setFeatureFlag(MCP_CLIENT_AUTH_FLAG, true);
    let listCalls = 0;

    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url = requestUrl(input);
      if (url === '/api/v1/agents/agent-123') return Promise.resolve(jsonResponse(TEST_AGENT));
      if (url === '/api/v1/agents/agent-123/mcp-auth/servers') {
        return Promise.resolve(jsonResponse({ servers: TEST_SERVERS }));
      }
      if (
        url === '/api/v1/agents/agent-123/mcp-auth/attempts?server_name=auth-probe' &&
        (!init?.method || init.method === 'GET')
      ) {
        listCalls++;
        if (listCalls === 1) {
          return Promise.resolve(jsonResponse({ attempts: [] }));
        }
        return Promise.resolve(
          jsonResponse({
            attempts: [
              makeAttempt({
                id: 'attempt-existing',
                state: 'awaiting_authorization',
                version: 2,
              }),
            ],
          })
        );
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts' && init?.method === 'POST') {
        return Promise.resolve(
          jsonResponse({ error: { code: 'busy', message: 'active attempt exists' } }, 409)
        );
      }
      return Promise.reject(new Error(`Unexpected fetch: ${url}`));
    });

    el = document.createElement('scion-page-agent-mcp-auth') as ScionPageAgentMcpAuth;
    el.agentId = 'agent-123';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-connect-btn"]')).not.toBeNull();
    });

    (el.shadowRoot?.querySelector('[data-testid="mcp-auth-connect-btn"]') as HTMLElement).click();

    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="mcp-auth-state-awaiting"]')
      ).not.toBeNull();
    });
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-cancel-btn"]')).not.toBeNull();
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-cancel-retry-btn"]')
    ).not.toBeNull();
  });

  it('navigates Continue in chat to the agent DM (not agent detail) when opened from agent-detail entry (R2)', async () => {
    setFeatureFlag(MCP_CLIENT_AUTH_FLAG, true);
    stateManager.setCurrentUserId('user-1');
    const dmKey = 'dm:agent:agent-123:user:user-1';
    window.history.replaceState(
      {},
      '',
      mcpAuthHref('agent-123', { returnTo: '/agents/agent-123' })
    );

    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = requestUrl(input);
      if (url === '/api/v1/agents/agent-123') return Promise.resolve(jsonResponse(TEST_AGENT));
      if (url === '/api/v1/agents/agent-123/mcp-auth/servers') {
        return Promise.resolve(jsonResponse({ servers: TEST_SERVERS }));
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts?server_name=auth-probe') {
        return Promise.resolve(
          jsonResponse({
            attempts: [
              makeAttempt({
                id: 'attempt-ready',
                state: 'ready',
                version: 5,
                verified_at: new Date().toISOString(),
                expires_at: new Date(Date.now() + 300_000).toISOString(),
              }),
            ],
          })
        );
      }
      return Promise.reject(new Error(`Unexpected fetch: ${url}`));
    });

    const navPaths: string[] = [];
    const onNav = (e: Event): void => {
      navPaths.push((e as CustomEvent<{ path: string }>).detail.path);
    };
    document.addEventListener('nav-click', onNav);

    el = document.createElement('scion-page-agent-mcp-auth') as ScionPageAgentMcpAuth;
    el.agentId = 'agent-123';
    document.body.appendChild(el);

    try {
      await vi.waitFor(() => {
        expect(
          el.shadowRoot?.querySelector('[data-testid="mcp-auth-continue-chat-btn"]')
        ).not.toBeNull();
      });

      const continueBtn = el.shadowRoot?.querySelector(
        '[data-testid="mcp-auth-continue-chat-btn"]'
      ) as HTMLElement;
      continueBtn.click();

      const expectedDmPath = `/chat/dm/${encodeURIComponent(dmKey)}`;
      expect(navPaths).toEqual([expectedDmPath]);
      const draftOnce = localStorage.getItem(chatDraftStorageKey(dmKey));
      expect(draftOnce).toContain('auth-probe');

      // Clicking Continue again does not duplicate the draft.
      continueBtn.click();
      expect(localStorage.getItem(chatDraftStorageKey(dmKey))).toBe(draftOnce);
    } finally {
      document.removeEventListener('nav-click', onNav);
    }
  });

  it('avoids doubled base-path URLs under a proxy BASE_URL for Back and Continue (R2)', async () => {
    vi.stubEnv('BASE_URL', '/foo/');
    setFeatureFlag(MCP_CLIENT_AUTH_FLAG, true);
    const convKey = 'dm:agent:agent-123:user:user-1';
    const chatAppPath = `/chat/dm/${encodeURIComponent(convKey)}`;
    const proxiedChatPathname = browserPath(chatAppPath);
    expect(proxiedChatPathname).toBe(`/foo${chatAppPath}`);

    // Simulates chat.ts / chat-thread.ts building the mcp-auth href with stripBasePath.
    const href = mcpAuthHref('agent-123', {
      returnTo: stripBasePath(proxiedChatPathname),
      conversationKey: convKey,
    });
    window.history.replaceState({}, '', browserPath(href));

    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = requestUrl(input);
      if (url === '/api/v1/agents/agent-123') return Promise.resolve(jsonResponse(TEST_AGENT));
      if (url === '/api/v1/agents/agent-123/mcp-auth/servers') {
        return Promise.resolve(jsonResponse({ servers: TEST_SERVERS }));
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts?server_name=auth-probe') {
        return Promise.resolve(
          jsonResponse({
            attempts: [
              makeAttempt({
                id: 'attempt-ready',
                state: 'ready',
                version: 5,
                verified_at: new Date().toISOString(),
                expires_at: new Date(Date.now() + 300_000).toISOString(),
              }),
            ],
          })
        );
      }
      return Promise.reject(new Error(`Unexpected fetch: ${url}`));
    });

    const navPaths: string[] = [];
    const onNav = (e: Event): void => {
      navPaths.push((e as CustomEvent<{ path: string }>).detail.path);
    };
    document.addEventListener('nav-click', onNav);

    // Do not set el.agentId explicitly so extractAgentIdFromPath() is also exercised under BASE_URL.
    el = document.createElement('scion-page-agent-mcp-auth') as ScionPageAgentMcpAuth;
    document.body.appendChild(el);

    try {
      await vi.waitFor(() => {
        expect(
          el.shadowRoot?.querySelector('[data-testid="mcp-auth-continue-chat-btn"]')
        ).not.toBeNull();
      });

      (el.shadowRoot?.querySelector('[data-testid="mcp-auth-back-btn"]') as HTMLElement).click();
      (
        el.shadowRoot?.querySelector('[data-testid="mcp-auth-continue-chat-btn"]') as HTMLElement
      ).click();

      expect(navPaths).toEqual([chatAppPath, chatAppPath]);
      expect(browserPath(navPaths[0])).toBe(`/foo${chatAppPath}`);
      expect(browserPath(navPaths[0])).not.toContain('/foo/foo/');
    } finally {
      document.removeEventListener('nav-click', onNav);
    }
  });

  it('renders multi-server selector with ?server= pre-selection, ineligibility reasons, and server switching', async () => {
    setFeatureFlag(MCP_CLIENT_AUTH_FLAG, true);
    window.history.replaceState({}, '', '/agents/agent-123/mcp-auth?server=scion-hub');

    const multiServers: McpAuthServerInfo[] = [
      {
        name: 'other-oauth',
        transport: 'streamable-http',
        url: 'https://other.example/mcp',
        scope: 'global',
        source: 'inline',
        eligible: true,
        callback_port: 0,
      },
      {
        name: 'scion-hub',
        transport: 'streamable-http',
        url: 'https://hub.example/mcp',
        scope: 'global',
        source: 'template',
        eligible: true,
        callback_port: 0,
      },
      {
        name: 'stdio-tool',
        transport: 'stdio',
        scope: 'global',
        source: 'template',
        eligible: false,
        ineligible_reason: 'unsupported_transport',
        callback_port: 0,
      },
      {
        name: 'static-auth',
        transport: 'streamable-http',
        url: 'https://static.example/mcp',
        scope: 'global',
        source: 'inline',
        eligible: false,
        ineligible_reason: 'static_authorization_header',
        callback_port: 0,
      },
    ];

    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = requestUrl(input);
      if (url === '/api/v1/agents/agent-123') return Promise.resolve(jsonResponse(TEST_AGENT));
      if (url === '/api/v1/agents/agent-123/mcp-auth/servers') {
        return Promise.resolve(jsonResponse({ servers: multiServers }));
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts?server_name=scion-hub') {
        return Promise.resolve(jsonResponse({ attempts: [] }));
      }
      if (url === '/api/v1/agents/agent-123/mcp-auth/attempts?server_name=other-oauth') {
        return Promise.resolve(
          jsonResponse({
            attempts: [
              makeAttempt({
                id: 'att-other',
                server_name: 'other-oauth',
                state: 'awaiting_authorization',
                callback_port: 49152,
                version: 2,
              }),
            ],
          })
        );
      }
      return Promise.reject(new Error(`Unexpected fetch: ${url}`));
    });

    el = document.createElement('scion-page-agent-mcp-auth') as ScionPageAgentMcpAuth;
    el.agentId = 'agent-123';
    document.body.appendChild(el);

    // Pre-selected scion-hub from ?server=scion-hub.
    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="mcp-auth-server-name"]')?.textContent?.trim()
      ).toBe('scion-hub');
    });
    expect(
      el.shadowRoot
        ?.querySelector('[data-testid="mcp-auth-server-option-scion-hub"]')
        ?.getAttribute('aria-pressed')
    ).toBe('true');
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-server-ineligible-stdio-tool"]')
        ?.textContent
    ).toContain('Only streamable-HTTP MCP servers support OAuth sign-in.');
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-server-ineligible-static-auth"]')
        ?.textContent
    ).toContain('static Authorization header');

    // Switch to other-oauth -> loads its active attempt and shows its ephemeral tunnel command.
    (
      el.shadowRoot?.querySelector(
        '[data-testid="mcp-auth-server-option-other-oauth"]'
      ) as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(
        el.shadowRoot?.querySelector('[data-testid="mcp-auth-state-awaiting"]')
      ).not.toBeNull();
    });
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-server-name"]')?.textContent?.trim()
    ).toBe('other-oauth');
    expect(
      el.shadowRoot?.querySelector('[data-testid="mcp-auth-tunnel-command"] code')?.textContent
    ).toBe('scion tunnel claude-probe --port 49152 --local-port 49152');
    expect(
      fetchSpy.mock.calls.some(
        ([u]) =>
          requestUrl(u) === '/api/v1/agents/agent-123/mcp-auth/attempts?server_name=other-oauth'
      )
    ).toBe(true);
  });

  it('renders empty state when agent has no configured MCP servers', async () => {
    setFeatureFlag(MCP_CLIENT_AUTH_FLAG, true);
    vi.spyOn(globalThis, 'fetch').mockImplementation((input) => {
      const url = requestUrl(input);
      if (url === '/api/v1/agents/agent-123') return Promise.resolve(jsonResponse(TEST_AGENT));
      if (url === '/api/v1/agents/agent-123/mcp-auth/servers') {
        return Promise.resolve(jsonResponse({ servers: [] }));
      }
      return Promise.reject(new Error(`Unexpected fetch: ${url}`));
    });

    el = document.createElement('scion-page-agent-mcp-auth') as ScionPageAgentMcpAuth;
    el.agentId = 'agent-123';
    document.body.appendChild(el);

    await vi.waitFor(() => {
      expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-empty-servers"]')).not.toBeNull();
    });
    expect(el.shadowRoot?.querySelector('[data-testid="mcp-auth-connect-btn"]')).toBeNull();
  });
});
