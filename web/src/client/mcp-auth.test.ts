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

import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  McpAuthApiError,
  buildTunnelCommand,
  cancelMcpAuthAttempt,
  checkMcpAuthAttempt,
  createMcpAuthAttempt,
  describeMcpAuthError,
  fetchMcpAuthAuthorizationLink,
  generateRequestId,
  getMcpAuthAttempt,
  isActivePollingState,
  isAttemptReadyFresh,
  isTerminalMcpAuthState,
  type McpAuthAttempt,
  type McpAuthErrorCode,
} from './mcp-auth.js';

function bodyAsString(body: BodyInit | null | undefined): string {
  return typeof body === 'string' ? body : '';
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

const ALL_BOUNDED_ERROR_CODES: McpAuthErrorCode[] = [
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
];

describe('mcp-auth client helpers', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('validates agent slug and integer port in buildTunnelCommand', () => {
    expect(buildTunnelCommand('claude-probe-1', 18541)).toBe(
      'scion tunnel claude-probe-1 --port 18541 --local-port 18541'
    );
    expect(buildTunnelCommand('agent_a.1', 8080)).toBe(
      'scion tunnel agent_a.1 --port 8080 --local-port 8080'
    );
    expect(buildTunnelCommand('bad; rm -rf /', 18541)).toBeNull();
    expect(buildTunnelCommand('-leading-dash', 18541)).toBeNull();
    expect(buildTunnelCommand('', 18541)).toBeNull();
    expect(buildTunnelCommand('claude-probe-1', 0)).toBeNull();
    expect(buildTunnelCommand('claude-probe-1', 70000)).toBeNull();
    expect(buildTunnelCommand('claude-probe-1', 18541.5)).toBeNull();
  });

  it('computes ready freshness strictly against expires_at', () => {
    const now = Date.parse('2026-11-29T18:00:00Z');
    expect(isAttemptReadyFresh({ state: 'ready', expires_at: '2026-11-29T18:05:00Z' }, now)).toBe(
      true
    );
    expect(isAttemptReadyFresh({ state: 'ready', expires_at: '2026-11-29T18:00:00Z' }, now)).toBe(
      false
    );
    expect(isAttemptReadyFresh({ state: 'ready', expires_at: '2026-11-29T17:59:59Z' }, now)).toBe(
      false
    );
    expect(
      isAttemptReadyFresh({ state: 'authorized', expires_at: '2026-11-29T18:05:00Z' }, now)
    ).toBe(false);
  });

  it('classifies terminal and active polling states', () => {
    expect(isActivePollingState('starting')).toBe(true);
    expect(isActivePollingState('awaiting_authorization')).toBe(true);
    expect(isActivePollingState('checking')).toBe(true);
    expect(isActivePollingState('authorized')).toBe(false);
    expect(isActivePollingState('verification_failed')).toBe(false);
    expect(isActivePollingState('ready')).toBe(false);

    expect(isTerminalMcpAuthState('ready')).toBe(true);
    expect(isTerminalMcpAuthState('cancelled')).toBe(true);
    expect(isTerminalMcpAuthState('expired')).toBe(true);
    expect(isTerminalMcpAuthState('failed')).toBe(true);
    expect(isTerminalMcpAuthState('authorized')).toBe(false);
  });

  it('provides distinct user-facing descriptions for every bounded error code', () => {
    for (const code of ALL_BOUNDED_ERROR_CODES) {
      const desc = describeMcpAuthError(code);
      expect(desc.title.length).toBeGreaterThan(0);
      expect(desc.detail.length).toBeGreaterThan(0);
      expect(desc.title).not.toBe('Authorization error');
    }
  });

  it('generates UUID-formatted request IDs', () => {
    const id = generateRequestId();
    expect(id).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i);
  });
});

describe('mcp-auth HTTP client', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  const sampleAttempt: McpAuthAttempt = {
    id: 'attempt-1',
    agent_id: 'agent-1',
    server_name: 'auth-probe',
    state: 'starting',
    version: 1,
    expires_at: '2026-11-29T18:05:00Z',
    callback_port: 18541,
    can_check: false,
  };

  it('POSTs /attempts with server_name, request_id, and mode', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockResolvedValueOnce(jsonResponse(sampleAttempt, 201));

    const result = await createMcpAuthAttempt('agent-1', {
      serverName: 'auth-probe',
      requestId: '11111111-1111-4111-8111-111111111111',
      mode: 'login',
    });

    expect(result).toEqual(sampleAttempt);
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    const [url, init] = fetchSpy.mock.calls[0];
    expect(url).toBe('/api/v1/agents/agent-1/mcp-auth/attempts');
    expect(init?.method).toBe('POST');
    expect(JSON.parse(bodyAsString(init?.body))).toEqual({
      server_name: 'auth-probe',
      request_id: '11111111-1111-4111-8111-111111111111',
      mode: 'login',
    });
  });

  it('GETs /attempts/{id} with cache no-store', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockResolvedValueOnce(
        jsonResponse({ ...sampleAttempt, state: 'awaiting_authorization', version: 2 })
      );

    const result = await getMcpAuthAttempt('agent-1', 'attempt-1');
    expect(result.state).toBe('awaiting_authorization');
    const [url, init] = fetchSpy.mock.calls[0];
    expect(url).toBe('/api/v1/agents/agent-1/mcp-auth/attempts/attempt-1');
    expect(init?.method).toBe('GET');
    expect(init?.cache).toBe('no-store');
  });

  it('POSTs /attempts/{id}/authorization-link with expected_version and no-store', async () => {
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      jsonResponse({
        url: 'https://as.example/auth/authorize?state=secret',
        expires_at: '2026-11-29T18:05:00Z',
        auth_host: 'as.example',
        requested_scope: 'probe:read',
      })
    );

    const link = await fetchMcpAuthAuthorizationLink('agent-1', 'attempt-1', 2);
    expect(link.auth_host).toBe('as.example');
    expect(link.requested_scope).toBe('probe:read');
    const [url, init] = fetchSpy.mock.calls[0];
    expect(url).toBe('/api/v1/agents/agent-1/mcp-auth/attempts/attempt-1/authorization-link');
    expect(init?.method).toBe('POST');
    expect(init?.cache).toBe('no-store');
    expect(JSON.parse(bodyAsString(init?.body))).toEqual({ expected_version: 2 });
  });

  it('POSTs /attempts/{id}/check and /cancel with expected_version', async () => {
    const fetchSpy = vi
      .spyOn(globalThis, 'fetch')
      .mockResolvedValueOnce(jsonResponse({ ...sampleAttempt, state: 'checking', version: 4 }, 202))
      .mockResolvedValueOnce(
        jsonResponse({ ...sampleAttempt, state: 'cancelled', version: 5, error_code: 'cancelled' })
      );

    const checked = await checkMcpAuthAttempt('agent-1', 'attempt-1', 3);
    expect(checked.state).toBe('checking');
    expect(fetchSpy.mock.calls[0][0]).toBe(
      '/api/v1/agents/agent-1/mcp-auth/attempts/attempt-1/check'
    );
    expect(JSON.parse(bodyAsString(fetchSpy.mock.calls[0][1]?.body))).toEqual({
      expected_version: 3,
    });

    const cancelled = await cancelMcpAuthAttempt('agent-1', 'attempt-1', 4);
    expect(cancelled.state).toBe('cancelled');
    expect(fetchSpy.mock.calls[1][0]).toBe(
      '/api/v1/agents/agent-1/mcp-auth/attempts/attempt-1/cancel'
    );
    expect(JSON.parse(bodyAsString(fetchSpy.mock.calls[1][1]?.body))).toEqual({
      expected_version: 4,
    });
  });

  it('throws structured McpAuthApiError with boundedCode on Hub error envelope', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      jsonResponse(
        {
          error: {
            code: 'configuration_mismatch',
            message: 'MCP server configuration does not match approved auth-probe profile',
          },
        },
        422
      )
    );

    await expect(
      createMcpAuthAttempt('agent-1', {
        serverName: 'auth-probe',
        requestId: '11111111-1111-4111-8111-111111111111',
      })
    ).rejects.toMatchObject({
      name: 'McpAuthApiError',
      status: 422,
      code: 'configuration_mismatch',
      boundedCode: 'configuration_mismatch',
    } satisfies Partial<McpAuthApiError>);
  });
});
