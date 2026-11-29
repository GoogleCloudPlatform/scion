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
 * Typed client for the private native MCP client OAuth endpoints under
 * `/api/v1/agents/{agent_id}/mcp-auth/...` (ptone/scion#10066, design.md §3).
 *
 * Security invariant: authorization URLs returned by `/authorization-link` are
 * returned transiently to the caller for immediate `window.open(..., 'noopener,noreferrer')`
 * and are never logged, persisted, or cached.
 */

import { apiFetch } from './api.js';

/** Single approved streamable-HTTP server name in the P1 vertical slice. */
export const MCP_AUTH_APPROVED_SERVER = 'auth-probe';

/** Recommended default loopback callback port for the P1 vertical slice. */
export const MCP_AUTH_DEFAULT_CALLBACK_PORT = 18541;

/** Polling interval while an attempt is in an active state (design.md §3). */
export const MCP_AUTH_POLL_INTERVAL_MS = 2000;

export type McpAuthMode = 'login' | 'check';

export type McpAuthAttemptState =
  | 'starting'
  | 'awaiting_authorization'
  | 'authorized'
  | 'checking'
  | 'verification_failed'
  | 'ready'
  | 'cancelled'
  | 'expired'
  | 'failed';

export type McpAuthErrorCode =
  | 'unsupported_client'
  | 'unsupported_runtime'
  | 'configuration_mismatch'
  | 'login_required'
  | 'busy'
  | 'url_parse_failed'
  | 'login_failed'
  | 'expired'
  | 'cancelled'
  | 'placement_changed'
  | 'permission_revoked'
  | 'session_lost'
  | 'verification_failed';

/** Sanitized attempt payload returned by the Hub (mirrors `pkg/mcpauth.SanitizedAttempt`). */
export interface McpAuthAttempt {
  id: string;
  agent_id: string;
  server_name: string;
  state: McpAuthAttemptState;
  version: number;
  expires_at: string;
  callback_port: number;
  error_code?: McpAuthErrorCode;
  can_check: boolean;
  verified_at?: string;
}

/**
 * Private authorization link response (mirrors `pkg/mcpauth.AuthorizationLinkResponse`).
 * Never store, log, or cache `url`.
 */
export interface McpAuthAuthorizationLink {
  url: string;
  expires_at: string;
  requested_scope?: string;
  auth_host?: string;
}

export interface CreateMcpAuthAttemptParams {
  serverName: string;
  requestId: string;
  mode?: McpAuthMode;
}

export interface McpAuthErrorDescription {
  title: string;
  detail: string;
  retryable: boolean;
}

const KNOWN_ERROR_CODES = new Set<McpAuthErrorCode>([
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
]);

/** Structured error thrown when a `/mcp-auth` endpoint returns a non-2xx response. */
export class McpAuthApiError extends Error {
  readonly status: number;
  readonly code: string;
  readonly boundedCode: McpAuthErrorCode | null;

  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = 'McpAuthApiError';
    this.status = status;
    this.code = code;
    this.boundedCode = isMcpAuthErrorCode(code) ? code : null;
  }
}

export function isMcpAuthErrorCode(value: string | undefined | null): value is McpAuthErrorCode {
  return typeof value === 'string' && KNOWN_ERROR_CODES.has(value as McpAuthErrorCode);
}

export function isTerminalMcpAuthState(state: McpAuthAttemptState): boolean {
  return state === 'ready' || state === 'cancelled' || state === 'expired' || state === 'failed';
}

export function isActivePollingState(state: McpAuthAttemptState): boolean {
  return state === 'starting' || state === 'awaiting_authorization' || state === 'checking';
}

/**
 * Returns true when an attempt is in `ready` state and its `expires_at`
 * freshness window has not elapsed. After `expires_at`, callers must display
 * "Previously verified; check again" rather than current Ready (design.md §4).
 */
export function isAttemptReadyFresh(
  attempt: Pick<McpAuthAttempt, 'state' | 'expires_at'>,
  nowMs: number = Date.now()
): boolean {
  if (attempt.state !== 'ready') return false;
  const expiresMs = Date.parse(attempt.expires_at);
  return Number.isFinite(expiresMs) && expiresMs > nowMs;
}

const VALID_AGENT_SLUG_RE = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$/;

/**
 * Builds the explicit tunnel command from a validated agent slug and integer
 * port (design.md §2). Returns null when either value fails validation so
 * untrusted strings are never interpolated into shell instructions.
 */
export function buildTunnelCommand(
  agentSlug: string | undefined | null,
  port: number
): string | null {
  if (!agentSlug || !VALID_AGENT_SLUG_RE.test(agentSlug)) {
    return null;
  }
  if (!Number.isInteger(port) || port < 1 || port > 65535) {
    return null;
  }
  return `scion tunnel ${agentSlug} --port ${port} --local-port ${port}`;
}

/** Generates a UUID v4 idempotency key for `POST /attempts`. */
export function generateRequestId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID();
  }
  // RFC 4122 v4 fallback using crypto.getRandomValues.
  const bytes = new Uint8Array(16);
  if (typeof crypto !== 'undefined' && typeof crypto.getRandomValues === 'function') {
    crypto.getRandomValues(bytes);
  } else {
    for (let i = 0; i < bytes.length; i++) {
      bytes[i] = Math.floor(Math.random() * 256);
    }
  }
  bytes[6] = ((bytes[6] ?? 0) & 0x0f) | 0x40;
  bytes[8] = ((bytes[8] ?? 0) & 0x3f) | 0x80;
  const hex = Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
}

/**
 * Maps every bounded `McpAuthErrorCode` from `pkg/mcpauth/types.go` to clear,
 * user-facing guidance without exposing internal details.
 */
export function describeMcpAuthError(code: string | undefined): McpAuthErrorDescription {
  switch (code) {
    case 'unsupported_client':
      return {
        title: 'Unsupported MCP client',
        detail:
          'This agent is not running the supported native Claude Code build required for MCP client authorization.',
        retryable: false,
      };
    case 'unsupported_runtime':
      return {
        title: 'Unsupported runtime',
        detail:
          'Native MCP client authorization is only supported for agents running on the Docker runtime.',
        retryable: false,
      };
    case 'configuration_mismatch':
      return {
        title: 'Server configuration mismatch',
        detail:
          'The configured auth-probe server definition does not match the approved streamable-HTTP OAuth profile or changed during the attempt.',
        retryable: false,
      };
    case 'login_required':
      return {
        title: 'Sign-in required',
        detail:
          'No valid authenticated session was found for auth-probe. Connect your account to sign in.',
        retryable: true,
      };
    case 'busy':
      return {
        title: 'Another attempt is in progress',
        detail:
          'An MCP authorization or connection check is already active for this agent and server. Wait for it to finish or cancel it before starting another.',
        retryable: true,
      };
    case 'url_parse_failed':
      return {
        title: 'Could not read authorization link',
        detail:
          'The native client did not produce a recognized authorization URL. Cancel or try connecting again.',
        retryable: true,
      };
    case 'login_failed':
      return {
        title: 'Sign-in failed',
        detail:
          'The native sign-in process exited without completing authorization. Confirm the local tunnel is running on localhost and try again.',
        retryable: true,
      };
    case 'expired':
      return {
        title: 'Attempt expired',
        detail:
          'This authorization attempt reached its 5-minute time limit before completing. Start a new connection attempt.',
        retryable: true,
      };
    case 'cancelled':
      return {
        title: 'Attempt cancelled',
        detail: 'You cancelled this authorization attempt. Start a new attempt when ready.',
        retryable: true,
      };
    case 'placement_changed':
      return {
        title: 'Agent container changed',
        detail:
          'The agent container or placement changed while this attempt was active. Start a fresh check or connection attempt against the current container.',
        retryable: true,
      };
    case 'permission_revoked':
      return {
        title: 'Permission revoked',
        detail:
          'Your permission to access or attach to this agent is no longer active. Authorization cannot continue.',
        retryable: false,
      };
    case 'session_lost':
      return {
        title: 'Session lost',
        detail:
          'The runtime broker session for this attempt is no longer available (for example after a broker restart). Start a new attempt.',
        retryable: true,
      };
    case 'verification_failed':
      return {
        title: 'Account connected; access not verified',
        detail:
          'The authenticated MCP health check did not succeed or returned an unrecognized result. Retry the connection check or sign in again.',
        retryable: true,
      };
    default:
      return {
        title: 'Authorization error',
        detail: 'The MCP authorization request could not be completed. Try again.',
        retryable: true,
      };
  }
}

interface HubErrorEnvelope {
  error?: { code?: string; message?: string } | string;
  code?: string;
  message?: string;
}

async function parseApiError(res: Response, fallbackMessage: string): Promise<McpAuthApiError> {
  let code = '';
  let message = fallbackMessage;
  try {
    const body = (await res.json()) as HubErrorEnvelope;
    if (body && typeof body.error === 'object' && body.error !== null) {
      if (typeof body.error.code === 'string') code = body.error.code;
      if (typeof body.error.message === 'string' && body.error.message)
        message = body.error.message;
    } else {
      if (typeof body?.code === 'string') code = body.code;
      if (typeof body?.error === 'string' && body.error) message = body.error;
      else if (typeof body?.message === 'string' && body.message) message = body.message;
    }
  } catch {
    // Keep fallback message when body is not JSON.
  }
  return new McpAuthApiError(res.status, code, message);
}

function mcpAuthBasePath(agentId: string): string {
  return `/api/v1/agents/${encodeURIComponent(agentId)}/mcp-auth`;
}

/**
 * Starts a new MCP auth login or check-only attempt (`POST /attempts`).
 */
export async function createMcpAuthAttempt(
  agentId: string,
  params: CreateMcpAuthAttemptParams
): Promise<McpAuthAttempt> {
  const res = await apiFetch(`${mcpAuthBasePath(agentId)}/attempts`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    suppressAccessDeniedToast: true,
    body: JSON.stringify({
      server_name: params.serverName,
      request_id: params.requestId,
      mode: params.mode ?? 'login',
    }),
  });
  if (!res.ok) {
    throw await parseApiError(res, 'Failed to start MCP authorization attempt');
  }
  return (await res.json()) as McpAuthAttempt;
}

/**
 * Polls sanitized attempt status (`GET /attempts/{id}`).
 */
export async function getMcpAuthAttempt(
  agentId: string,
  attemptId: string
): Promise<McpAuthAttempt> {
  const res = await apiFetch(
    `${mcpAuthBasePath(agentId)}/attempts/${encodeURIComponent(attemptId)}`,
    {
      method: 'GET',
      cache: 'no-store',
      suppressAccessDeniedToast: true,
    }
  );
  if (!res.ok) {
    throw await parseApiError(res, 'Failed to load MCP authorization status');
  }
  return (await res.json()) as McpAuthAttempt;
}

/**
 * Fetches the transient authorization link from broker memory
 * (`POST /attempts/{id}/authorization-link`).
 *
 * Callers must open `url` immediately with `noopener,noreferrer` and never
 * persist, cache, render, or log it.
 */
export async function fetchMcpAuthAuthorizationLink(
  agentId: string,
  attemptId: string,
  expectedVersion: number
): Promise<McpAuthAuthorizationLink> {
  const res = await apiFetch(
    `${mcpAuthBasePath(agentId)}/attempts/${encodeURIComponent(attemptId)}/authorization-link`,
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      cache: 'no-store',
      suppressAccessDeniedToast: true,
      body: JSON.stringify({ expected_version: expectedVersion }),
    }
  );
  if (!res.ok) {
    throw await parseApiError(res, 'Failed to retrieve authorization link');
  }
  return (await res.json()) as McpAuthAuthorizationLink;
}

/**
 * Triggers a native health check on an `authorized` or `verification_failed`
 * attempt (`POST /attempts/{id}/check`).
 */
export async function checkMcpAuthAttempt(
  agentId: string,
  attemptId: string,
  expectedVersion: number
): Promise<McpAuthAttempt> {
  const res = await apiFetch(
    `${mcpAuthBasePath(agentId)}/attempts/${encodeURIComponent(attemptId)}/check`,
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      cache: 'no-store',
      suppressAccessDeniedToast: true,
      body: JSON.stringify({ expected_version: expectedVersion }),
    }
  );
  if (!res.ok) {
    throw await parseApiError(res, 'Failed to start connection check');
  }
  return (await res.json()) as McpAuthAttempt;
}

/**
 * Cancels an active attempt via CAS (`POST /attempts/{id}/cancel`).
 */
export async function cancelMcpAuthAttempt(
  agentId: string,
  attemptId: string,
  expectedVersion: number
): Promise<McpAuthAttempt> {
  const res = await apiFetch(
    `${mcpAuthBasePath(agentId)}/attempts/${encodeURIComponent(attemptId)}/cancel`,
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      cache: 'no-store',
      suppressAccessDeniedToast: true,
      body: JSON.stringify({ expected_version: expectedVersion }),
    }
  );
  if (!res.ok) {
    throw await parseApiError(res, 'Failed to cancel MCP authorization attempt');
  }
  return (await res.json()) as McpAuthAttempt;
}
