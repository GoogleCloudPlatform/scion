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
 * HTTP client and input validation helpers for interactive HTML artifact apps
 * (/api/v1/artifacts/{id}/app/*, ptone/scion#12159).
 */

import { apiFetch } from './api.js';

export type AppFieldKind = 'string' | 'boolean' | 'integer' | 'enum';

export interface AppFieldSchema {
  kind: AppFieldKind;
  type?: string | undefined;
  maxLength?: number | undefined;
  minimum?: number | undefined;
  maximum?: number | undefined;
  enum?: string[] | undefined;
}

export type AppActionConfirmation = 'default' | 'none' | 'always';

export interface AppActionContract {
  name: string;
  label: string;
  mode: string;
  confirmation?: AppActionConfirmation | undefined;
  input: Record<string, AppFieldSchema>;
  output: Record<string, AppFieldSchema>;
}

/**
 * Resolves an action's confirmation policy fail-closed:
 * undefined / '' / 'default' -> 'default'
 * 'none' -> 'none'
 * 'always' or any unrecognized non-empty value -> 'always'
 */
export function resolveActionConfirmation(
  action: Pick<AppActionContract, 'confirmation'> | null | undefined
): AppActionConfirmation {
  const raw: unknown = action?.confirmation;
  if (raw === undefined || raw === '' || raw === 'default') return 'default';
  if (raw === 'none') return 'none';
  return 'always';
}

export type AppOwnerAvailability = 'available' | 'auto_wake' | 'suspended' | 'unavailable';
export type AppStateScope = 'shared' | 'viewer';

export interface AppLoadResponse {
  seq: number;
  currentSeq?: number | undefined;
  ownerAgentId?: string | undefined;
  ownerDisplayName?: string | undefined;
  ownerAvailability?: AppOwnerAvailability | undefined;
  ownerWaking?: boolean | undefined;
  canResumeOwner?: boolean | undefined;
  digest?: string | undefined;
  actions: AppActionContract[];
  enabled: boolean;
  canModify?: boolean | undefined;
  binding?: string | undefined;
  expiresAt?: string | undefined;
  stateScope?: AppStateScope | undefined;
  state?: Record<string, AppScalarValue> | undefined;
  stateRevision?: number | undefined;
}

export type AppRequestState =
  | 'queued'
  | 'claimed'
  | 'sent'
  | 'completed'
  | 'failed'
  | 'expired'
  | 'canceled';

export interface AppCreateRequestReceipt {
  id: string;
  seq: number;
  state: AppRequestState;
  revision: number;
  deadline: string;
}

export interface AppViewerRequestProjection {
  id: string;
  seq: number;
  currentSeq?: number | undefined;
  action: string;
  state: AppRequestState;
  revision: number;
  createdAt: string;
  deadline: string;
  completedAt?: string | undefined;
  result?: Record<string, unknown> | undefined;
  error?: string | undefined;
}

export interface AppViewerHistoryResponse {
  requests: AppViewerRequestProjection[];
  nextCursor?: string | undefined;
}

export type AppScalarValue = string | number | boolean;

export const APP_ACTION_MODIFY = '$scion_modify_app';
export const APP_LOAD_CAPABILITY_ACTION_CONFIRMATION = 'action_confirmation_v1';
export const MAX_APP_STRING_LENGTH = 2000;
export const MAX_APP_PAYLOAD_BYTES = 16 * 1024;
export const MIN_APP_INT_VALUE = -2147483647;
export const MAX_APP_INT_VALUE = 2147483647;

export class AppApiError extends Error {
  readonly status: number;
  readonly code: string;

  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = 'AppApiError';
    this.status = status;
    this.code = code;
  }
}

export function isTerminalAppRequestState(state: string): boolean {
  return state === 'completed' || state === 'failed' || state === 'expired' || state === 'canceled';
}

/** Generate a canonical lowercase UUIDv4 operation identifier. */
export function generateOperationId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID().toLowerCase();
  }
  const bytes = new Uint8Array(16);
  if (typeof crypto !== 'undefined' && typeof crypto.getRandomValues === 'function') {
    crypto.getRandomValues(bytes);
  } else {
    for (let i = 0; i < bytes.length; i++) {
      bytes[i] = Math.floor(Math.random() * 256);
    }
  }
  bytes[6] = (bytes[6] & 0x0f) | 0x40;
  bytes[8] = (bytes[8] & 0x3f) | 0x80;
  const hex = Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
}

const FORBIDDEN_KEYS = new Set(['__proto__', 'constructor', 'prototype']);

function isPlainRecord(val: unknown): val is Record<string, unknown> {
  if (typeof val !== 'object' || val === null || Array.isArray(val)) return false;
  const proto: unknown = Object.getPrototypeOf(val);
  return proto === Object.prototype || proto === null;
}

/**
 * Validates and normalizes untrusted frame input against a Hub-provided
 * AppActionContract. Produces a flat, key-sorted record of scalar values.
 */
export function validateAndNormalizeAppInput(
  action: AppActionContract,
  rawInput: unknown
): { ok: true; normalized: Record<string, AppScalarValue> } | { ok: false; reason: string } {
  if (!isPlainRecord(rawInput) || !isPlainRecord(action.input)) {
    return { ok: false, reason: 'invalid_input' };
  }
  const schemaKeys = Object.keys(action.input).sort();
  const rawKeys = Object.keys(rawInput);

  for (const k of rawKeys) {
    if (FORBIDDEN_KEYS.has(k) || !Object.prototype.hasOwnProperty.call(action.input, k)) {
      return { ok: false, reason: 'invalid_input' };
    }
  }
  if (rawKeys.length !== schemaKeys.length) {
    return { ok: false, reason: 'invalid_input' };
  }

  const normalized: Record<string, AppScalarValue> = {};
  for (const key of schemaKeys) {
    const schema = action.input[key];
    const val = rawInput[key];
    switch (schema.kind) {
      case 'string': {
        if (typeof val !== 'string' || val.includes('\0')) {
          return { ok: false, reason: 'invalid_input' };
        }
        const maxLen = schema.maxLength ?? 2000;
        const scalarLen = Array.from(val).length;
        if (scalarLen < 1 || scalarLen > maxLen) {
          return { ok: false, reason: 'invalid_input' };
        }
        normalized[key] = val;
        break;
      }
      case 'boolean': {
        if (typeof val !== 'boolean') {
          return { ok: false, reason: 'invalid_input' };
        }
        normalized[key] = val;
        break;
      }
      case 'integer': {
        if (
          typeof val !== 'number' ||
          !Number.isInteger(val) ||
          val < MIN_APP_INT_VALUE ||
          val > MAX_APP_INT_VALUE
        ) {
          return { ok: false, reason: 'invalid_input' };
        }
        if (schema.minimum !== undefined && val < schema.minimum) {
          return { ok: false, reason: 'invalid_input' };
        }
        if (schema.maximum !== undefined && val > schema.maximum) {
          return { ok: false, reason: 'invalid_input' };
        }
        normalized[key] = val;
        break;
      }
      case 'enum': {
        if (typeof val !== 'string' || !Array.isArray(schema.enum) || !schema.enum.includes(val)) {
          return { ok: false, reason: 'invalid_input' };
        }
        normalized[key] = val;
        break;
      }
      default:
        return { ok: false, reason: 'invalid_input' };
    }
  }

  try {
    const encoded = new TextEncoder().encode(JSON.stringify(normalized));
    if (encoded.byteLength > MAX_APP_PAYLOAD_BYTES) {
      return { ok: false, reason: 'payload_too_large' };
    }
  } catch {
    return { ok: false, reason: 'invalid_input' };
  }

  return { ok: true, normalized };
}

/**
 * Formats a safe, human-readable error message from a stable server error code.
 * Never surfaces raw agent errors.
 */
export function safeAppErrorMessage(code?: string): string {
  switch (code) {
    case 'agent_temporarily_unavailable':
      return 'The owning agent is temporarily unavailable. Check that it is running and retry.';
    case 'agent_unavailable':
      return 'The owning agent is unavailable and could not handle this request.';
    case 'cannot_answer':
      return 'The owning agent could not answer this request.';
    case 'expired':
    case 'request_expired':
      return 'This request expired before the owning agent replied.';
    case 'authority_revoked':
    case 'forbidden':
      return 'You are no longer authorized to run actions on this app.';
    case 'policy_denied':
      return 'This action was blocked by project message policy.';
    case 'stale_version':
      return 'A newer version of this artifact was published. Reload to use the latest version.';
    case 'app_disabled':
      return 'Interactive actions are disabled for this artifact version.';
    case 'binding_expired':
      return 'Your app session expired. Reload the version to continue.';
    case 'quota_exceeded':
      return 'Too many requests in progress. Wait a moment and try again.';
    case 'delivery_failed':
      return 'Could not deliver the request to the owning agent.';
    case 'record_expired':
      return 'This request result has expired and is no longer available.';
    case 'canceled':
      return 'This request was canceled.';
    default:
      return 'The request could not be completed.';
  }
}

async function parseErrorResponse(res: Response): Promise<AppApiError> {
  let code = 'request_failed';
  let message = `Request failed (${res.status})`;
  try {
    const body = (await res.json()) as {
      error?: string | { code?: string; message?: string };
      code?: string;
      message?: string;
    };
    if (body && typeof body === 'object') {
      if (body.error && typeof body.error === 'object') {
        if (typeof body.error.code === 'string' && body.error.code) code = body.error.code;
        if (typeof body.error.message === 'string' && body.error.message) {
          message = body.error.message;
        }
      } else {
        if (typeof body.code === 'string' && body.code) code = body.code;
        else if (typeof body.error === 'string' && body.error) code = body.error;
        if (typeof body.message === 'string' && body.message) message = body.message;
      }
    }
  } catch {
    // ignore non-JSON body
  }
  return new AppApiError(res.status, code, message);
}

function appBase(artifactId: string): string {
  return `/api/v1/artifacts/${encodeURIComponent(artifactId)}/app`;
}

export async function loadArtifactApp(
  artifactId: string,
  params: { seq: number; mountId: string; surface?: 'web' },
  signal?: AbortSignal
): Promise<AppLoadResponse> {
  const res = await apiFetch(`${appBase(artifactId)}/load`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      seq: params.seq,
      mountId: params.mountId,
      surface: params.surface ?? 'web',
      capabilities: [APP_LOAD_CAPABILITY_ACTION_CONFIRMATION],
    }),
    signal: signal ?? null,
  });
  if (!res.ok) {
    throw await parseErrorResponse(res);
  }
  return (await res.json()) as AppLoadResponse;
}

export async function createArtifactAppRequest(
  artifactId: string,
  params: {
    binding: string;
    mountId: string;
    operationId: string;
    action: string;
    input: Record<string, AppScalarValue>;
  },
  signal?: AbortSignal
): Promise<AppCreateRequestReceipt> {
  const res = await apiFetch(`${appBase(artifactId)}/requests`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(params),
    signal: signal ?? null,
  });
  if (!res.ok) {
    throw await parseErrorResponse(res);
  }
  return (await res.json()) as AppCreateRequestReceipt;
}

export async function createArtifactAppModifyRequest(
  artifactId: string,
  params: {
    binding: string;
    mountId: string;
    operationId: string;
    instructions: string;
  },
  signal?: AbortSignal
): Promise<AppCreateRequestReceipt> {
  const res = await apiFetch(`${appBase(artifactId)}/modify`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(params),
    signal: signal ?? null,
  });
  if (!res.ok) {
    throw await parseErrorResponse(res);
  }
  return (await res.json()) as AppCreateRequestReceipt;
}

export async function getArtifactAppRequest(
  artifactId: string,
  requestId: string,
  signal?: AbortSignal
): Promise<AppViewerRequestProjection> {
  const res = await apiFetch(`${appBase(artifactId)}/requests/${encodeURIComponent(requestId)}`, {
    method: 'GET',
    signal: signal ?? null,
  });
  if (!res.ok) {
    throw await parseErrorResponse(res);
  }
  return (await res.json()) as AppViewerRequestProjection;
}

/**
 * Long-polls a single request for changes after `afterRevision`.
 * Returns `null` on HTTP 204 (timeout with no state change).
 */
export async function waitArtifactAppRequest(
  artifactId: string,
  requestId: string,
  afterRevision: number,
  signal?: AbortSignal
): Promise<AppViewerRequestProjection | null> {
  const url = `${appBase(artifactId)}/requests/${encodeURIComponent(requestId)}/wait?after=${encodeURIComponent(String(afterRevision))}`;
  const res = await apiFetch(url, {
    method: 'GET',
    signal: signal ?? null,
  });
  if (res.status === 204) {
    return null;
  }
  if (!res.ok) {
    throw await parseErrorResponse(res);
  }
  return (await res.json()) as AppViewerRequestProjection;
}

export async function listArtifactAppRequests(
  artifactId: string,
  seq: number,
  opts?: { limit?: number | undefined; cursor?: string | undefined },
  signal?: AbortSignal
): Promise<AppViewerHistoryResponse> {
  const q = new URLSearchParams({ version: String(seq) });
  if (opts?.limit !== undefined) q.set('limit', String(opts.limit));
  if (opts?.cursor) q.set('cursor', opts.cursor);
  const res = await apiFetch(`${appBase(artifactId)}/requests?${q.toString()}`, {
    method: 'GET',
    signal: signal ?? null,
  });
  if (!res.ok) {
    throw await parseErrorResponse(res);
  }
  return (await res.json()) as AppViewerHistoryResponse;
}
