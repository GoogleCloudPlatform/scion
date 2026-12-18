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
import { can, type Agent } from '../shared/types.js';

/** Polling interval while an attempt is in an active state (design.md §3). */
export const MCP_AUTH_POLL_INTERVAL_MS = 2000;

const VALID_ATTEMPT_ID_RE = /^[a-zA-Z0-9_-]{1,128}$/;
const VALID_MCP_SERVER_NAME_RE = /^[A-Za-z0-9](?:[A-Za-z0-9_-]{0,126}[A-Za-z0-9])?$/;

/**
 * Validates an MCP server name (1-128 ASCII chars, alphanumeric start/end,
 * interior `[A-Za-z0-9_-]`, matching `pkg/mcpauth.ValidateServerName`).
 */
export function isValidMcpServerName(name: string | null | undefined): name is string {
  return typeof name === 'string' && VALID_MCP_SERVER_NAME_RE.test(name);
}

export interface McpAuthHrefOptions {
  /** Safe relative in-app path (e.g. `/chat/dm/...` or `/chat/space/.../thread/...`). */
  returnTo?: string | null;
  /** Conversation key used to seed a non-secret continuation draft on explicit return. */
  conversationKey?: string | null;
  /** Optional MCP server name to pre-select on `/agents/:id/mcp-auth`. */
  serverName?: string | null;
}

export interface McpAuthReturnContext {
  returnTo: string | null;
  conversationKey: string | null;
  attemptId: string | null;
  serverName: string | null;
}

export type McpAuthUnsupportedCode =
  | 'non_creator'
  | 'no_attach_permission'
  | 'unsupported_client'
  | 'unsupported_runtime'
  | 'configuration_mismatch'
  | 'agent_not_running';

export interface McpAuthUnsupportedReason {
  code: McpAuthUnsupportedCode;
  title: string;
  detail: string;
}

const RETURN_PATH_SENTINEL_ORIGIN = 'https://scion.invalid';

/**
 * Validates that a return path is a safe relative in-app route (no scheme,
 * protocol-relative URL, backslash, or C0/DEL control characters).
 */
export function sanitizeMcpAuthReturnPath(path: string | null | undefined): string | null {
  if (!path) return null;
  // Reject control characters (including CR, LF, TAB, NUL) and backslashes anywhere.
  // eslint-disable-next-line no-control-regex
  if (/[\u0000-\u001f\u007f\\]/.test(path)) return null;
  const trimmed = path.trim();
  if (!trimmed.startsWith('/') || trimmed.startsWith('//')) return null;
  // Reject leading percent-encoded backslash or slash (e.g. `/%5Cevil`, `/%2Fevil`).
  if (/^\/(?:%5c|%2f)/i.test(trimmed)) return null;
  try {
    const resolved = new URL(trimmed, RETURN_PATH_SENTINEL_ORIGIN);
    if (resolved.origin !== RETURN_PATH_SENTINEL_ORIGIN) return null;
    if (!resolved.pathname.startsWith('/') || resolved.pathname.startsWith('//')) return null;
    return `${resolved.pathname}${resolved.search}${resolved.hash}`;
  } catch {
    return null;
  }
}

/**
 * Builds the private review view path (`/agents/:id/mcp-auth`) with optional
 * return-to-chat navigation context. Never embeds attempt-private data or secrets.
 */
export function mcpAuthHref(agentId: string, options?: McpAuthHrefOptions): string {
  const base = `/agents/${encodeURIComponent(agentId)}/mcp-auth`;
  if (!options) return base;
  const params = new URLSearchParams();
  const safeReturn = sanitizeMcpAuthReturnPath(options.returnTo);
  if (safeReturn) {
    params.set('returnTo', safeReturn);
  }
  const conv = options.conversationKey?.trim();
  if (conv && !/[\r\n]/.test(conv)) {
    params.set('conv', conv);
  }
  const server = options.serverName?.trim();
  if (isValidMcpServerName(server)) {
    params.set('server', server);
  }
  const q = params.toString();
  return q ? `${base}?${q}` : base;
}

/** Parses optional return context, attempt ID, and server name from `window.location.search`. */
export function parseMcpAuthReturnContext(search: string): McpAuthReturnContext {
  const params = new URLSearchParams(search);
  const returnTo = sanitizeMcpAuthReturnPath(params.get('returnTo'));
  const rawConv = params.get('conv')?.trim() ?? '';
  const conversationKey = rawConv && !/[\r\n]/.test(rawConv) ? rawConv : null;
  const rawAttempt = params.get('attempt')?.trim() ?? '';
  const attemptId = VALID_ATTEMPT_ID_RE.test(rawAttempt) ? rawAttempt : null;
  const rawServer = params.get('server')?.trim() ?? '';
  const serverName = isValidMcpServerName(rawServer) ? rawServer : null;
  return { returnTo, conversationKey, attemptId, serverName };
}

/**
 * Selects the creator-owned current attempt from a newest-first list returned by
 * `GET /api/v1/agents/{id}/mcp-auth/attempts`: prefers the newest non-terminal
 * attempt, otherwise falls back to the newest recorded attempt.
 */
export function selectCurrentMcpAuthAttempt(attempts: McpAuthAttempt[]): McpAuthAttempt | null {
  if (!attempts || attempts.length === 0) return null;
  const active = attempts.find((a) => !isTerminalMcpAuthState(a.state));
  return active ?? attempts[0] ?? null;
}

/**
 * Returns a non-secret suggested continuation draft for the chat composer
 * after an attempt reaches `ready` (design.md §2). Never auto-sent.
 */
export function buildMcpAuthContinuationDraft(serverName?: string | null): string {
  const trimmed = serverName?.trim();
  if (isValidMcpServerName(trimmed)) {
    return `MCP server ${trimmed} is connected and verified. Please continue.`;
  }
  return 'MCP server is connected and verified. Please continue.';
}

/**
 * Evaluates client-visible v1 capability/eligibility preconditions for an agent
 * so unsupported states are explained clearly before attempting login.
 *
 * When optional fields are absent on compact/partial payloads, returns null and
 * leaves enforcement to the Hub (which is always authoritative).
 */
export function evaluateMcpAuthSupport(
  agent: Agent | null | undefined,
  currentUserId?: string | null
): McpAuthUnsupportedReason | null {
  if (!agent) return null;

  if (agent.createdBy && currentUserId && agent.createdBy !== currentUserId) {
    return {
      code: 'non_creator',
      title: 'Creator-only authorization',
      detail:
        'Only the human user who created this agent can manage its private MCP authorization in v1. Shared multi-user agents and visitor sessions are not supported.',
    };
  }

  if (agent._capabilities && !can(agent._capabilities, 'attach')) {
    return {
      code: 'no_attach_permission',
      title: 'Attach permission required',
      detail:
        'You do not have attach-level runtime permission on this agent, so native MCP authorization cannot be started.',
    };
  }

  if (agent.runtime && agent.runtime.trim().toLowerCase() !== 'docker') {
    return {
      code: 'unsupported_runtime',
      title: 'Unsupported runtime',
      detail: `Native MCP client authorization is only supported for agents running on the Docker runtime (this agent uses ${agent.runtime}).`,
    };
  }

  const harness = (agent.resolvedHarness || agent.harnessConfig || '').trim();
  if (harness && !harness.toLowerCase().includes('claude')) {
    return {
      code: 'unsupported_client',
      title: 'Unsupported MCP client',
      detail: `Native MCP client authorization is currently supported only for Claude Code agents (this agent uses ${harness}).`,
    };
  }

  if (agent.phase && agent.phase !== 'running') {
    return {
      code: 'agent_not_running',
      title: 'Agent is not running',
      detail: `Start or resume this agent before connecting or checking its MCP authorization (current phase: ${agent.phase}).`,
    };
  }

  return null;
}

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

export type McpAuthServerSource = 'inline' | 'template';

export type McpAuthIneligibleReason =
  | 'invalid_name'
  | 'unsupported_transport'
  | 'missing_url'
  | 'invalid_url'
  | 'static_authorization_header'
  | 'unsupported_scope';

/**
 * Sanitized effective MCP server returned by `GET /api/v1/agents/{id}/mcp-auth/servers`
 * (mirrors `pkg/mcpauth.SanitizedServer`). Never includes headers, env, command, or args.
 */
export interface McpAuthServerInfo {
  name: string;
  transport: string;
  url?: string;
  scope: string;
  source: McpAuthServerSource;
  eligible: boolean;
  ineligible_reason?: McpAuthIneligibleReason;
  callback_port: number;
  latest_attempt?: McpAuthAttempt;
}

/** Human-readable explanation for why a configured MCP server is ineligible for OAuth sign-in. */
export function describeMcpAuthIneligibleReason(
  reason: McpAuthIneligibleReason | undefined
): string {
  switch (reason) {
    case 'invalid_name':
      return 'Server name contains unsupported characters for native OAuth sign-in.';
    case 'unsupported_transport':
      return 'Only streamable-HTTP MCP servers support OAuth sign-in.';
    case 'missing_url':
      return 'No server URL is configured for this MCP server.';
    case 'invalid_url':
      return 'Server URL must use https:// (or loopback http:// for local testing).';
    case 'static_authorization_header':
      return 'This server already uses a static Authorization header instead of OAuth.';
    case 'unsupported_scope':
      return 'Project-scoped MCP servers are not yet supported; use global scope.';
    default:
      return 'This MCP server is not eligible for native OAuth sign-in.';
  }
}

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
export function describeMcpAuthError(
  code: string | undefined,
  serverName?: string | null
): McpAuthErrorDescription {
  const trimmedServer = serverName?.trim();
  const target = isValidMcpServerName(trimmedServer) ? trimmedServer : 'this MCP server';
  switch (code) {
    case 'unsupported_client':
      return {
        title: 'Unsupported MCP client',
        detail:
          'This agent is not running a supported native Claude Code build required for MCP client authorization.',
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
        detail: `The configured server definition for ${target} is not eligible for streamable-HTTP OAuth sign-in or changed during the attempt.`,
        retryable: false,
      };
    case 'login_required':
      return {
        title: 'Sign-in required',
        detail: `No valid authenticated session was found for ${target}. Connect your account to sign in.`,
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
 * Lists the agent's effective MCP servers (template merged with inline overrides)
 * with eligibility metadata (`GET /servers`, `Cache-Control: no-store`).
 */
export async function listMcpAuthServers(agentId: string): Promise<McpAuthServerInfo[]> {
  const res = await apiFetch(`${mcpAuthBasePath(agentId)}/servers`, {
    method: 'GET',
    cache: 'no-store',
    suppressAccessDeniedToast: true,
  });
  if (!res.ok) {
    throw await parseApiError(res, 'Failed to load configured MCP servers');
  }
  const body = (await res.json()) as { servers?: McpAuthServerInfo[] };
  return Array.isArray(body?.servers) ? body.servers : [];
}

/**
 * Lists creator-owned sanitized attempts ordered newest-first
 * (`GET /attempts`, optional `?server_name=` filter, `Cache-Control: no-store`).
 */
export async function listMcpAuthAttempts(
  agentId: string,
  serverName?: string
): Promise<McpAuthAttempt[]> {
  const query = serverName ? `?server_name=${encodeURIComponent(serverName)}` : '';
  const res = await apiFetch(`${mcpAuthBasePath(agentId)}/attempts${query}`, {
    method: 'GET',
    cache: 'no-store',
    suppressAccessDeniedToast: true,
  });
  if (!res.ok) {
    throw await parseApiError(res, 'Failed to load MCP authorization attempts');
  }
  const body = (await res.json()) as { attempts?: McpAuthAttempt[] };
  return Array.isArray(body?.attempts) ? body.attempts : [];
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
