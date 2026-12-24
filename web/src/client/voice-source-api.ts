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
 * Typed REST client for S7 Voice Mode recall source reopen
 * (`GET /api/v1/delegate/sources/{message_id}`, ptone/scion#12544).
 *
 * Lazy-only module: never imported from `main.ts`, `state.ts`, `login.ts`,
 * or `home.ts` so `assets/main.js` stays within its bundle budget.
 *
 * Read-only: performs zero writes and never marks a reply presented or
 * acknowledged. Callers MUST render `source.body` via text nodes (`textContent`)
 * only and never render a body on error states.
 */

import { apiFetch, type ApiFetchOptions } from './api.js';
import type { PendingReplyParentView } from './voice-protocol.js';

export type DelegateSourceKind = 'reply' | 'sent';
export type DelegateSourceHeardState = 'played' | 'unheard' | 'dismissed' | 'expired_unheard';
export type DelegateSourceReplyState = 'pending' | 'presented' | 'acknowledged' | 'revoked';
export type DelegateSourceParentStatus = 'verified' | 'missing_parent' | 'unlinked';
export type DelegateSourceDeliveryState = 'sent' | 'failed' | 'pending' | 'unknown_no_receipt';

export interface DelegateSourceResponse {
  messageId: string;
  kind: DelegateSourceKind;
  delegateId: string;
  conversationId: string;
  agentId: string;
  agentSlug: string;
  speaker: string;
  recipient: string;
  projectId?: string;
  projectSlug?: string;
  /** Verbatim original plain text; render via textContent ONLY. */
  body: string;
  recordedAt: string;
  mentions?: string[];

  // Present when kind === 'reply':
  heard?: DelegateSourceHeardState;
  replyState?: DelegateSourceReplyState;
  revoked?: boolean;
  verifiedLink?: boolean;
  parentStatus?: DelegateSourceParentStatus;
  replyToMessageId?: string;
  parent?: PendingReplyParentView;

  // Present when kind === 'sent':
  delivery?: DelegateSourceDeliveryState;
}

export type DelegateSourceErrorKind =
  | 'unavailable'
  | 'expired'
  | 'experiment_disabled'
  | 'unauthorized'
  | 'forbidden'
  | 'lookup_failed';

export type DelegateSourceFetchResult =
  | { readonly ok: true; readonly source: DelegateSourceResponse }
  | { readonly ok: false; readonly kind: DelegateSourceErrorKind; readonly message: string };

export const SOURCE_UNAVAILABLE_COPY = 'That source is no longer available to you.';
export const SOURCE_EXPIRED_COPY = 'The original is older than 7 days and is no longer kept.';
export const SOURCE_LOOKUP_FAILED_COPY = "Couldn't check the Hub right now.";
export const SOURCE_EXPERIMENT_DISABLED_COPY = 'Feature disabled.';
export const SOURCE_UNAUTHORIZED_COPY = 'Sign in required.';
export const SOURCE_FORBIDDEN_COPY = 'Access denied.';

export type DelegateSourceFetcher = (input: string, init?: ApiFetchOptions) => Promise<Response>;

interface ErrorEnvelope {
  error?: {
    code?: unknown;
    message?: unknown;
  };
}

function readErrorCode(payload: unknown): string {
  if (!payload || typeof payload !== 'object') return '';
  const err = (payload as ErrorEnvelope).error;
  if (!err || typeof err !== 'object') return '';
  return typeof err.code === 'string' ? err.code : '';
}

function isValidSourceResponse(payload: unknown): payload is DelegateSourceResponse {
  if (!payload || typeof payload !== 'object') return false;
  const p = payload as Record<string, unknown>;
  if (typeof p.messageId !== 'string' || p.messageId.trim() === '') return false;
  if (p.kind !== 'reply' && p.kind !== 'sent') return false;
  if (typeof p.body !== 'string') return false;
  if (typeof p.recordedAt !== 'string') return false;
  if (typeof p.agentSlug !== 'string') return false;
  if (typeof p.speaker !== 'string') return false;
  if (typeof p.recipient !== 'string') return false;
  return true;
}

/**
 * Fetches an authorized original source reply or outbound message via
 * `GET /api/v1/delegate/sources/{message_id}` (S7 contract).
 *
 * Non-enumerating: 404 `source_unavailable` (not found, revoked, deleted agent,
 * cross-user, malformed ID) always maps to `unavailable` with clean copy and no body.
 */
export async function fetchDelegateSource(
  messageId: string,
  options?: {
    signal?: AbortSignal;
    fetcher?: DelegateSourceFetcher;
  }
): Promise<DelegateSourceFetchResult> {
  const trimmed = messageId.trim();
  if (!trimmed) {
    return { ok: false, kind: 'unavailable', message: SOURCE_UNAVAILABLE_COPY };
  }

  const fetcher = options?.fetcher ?? apiFetch;
  let res: Response;
  try {
    res = await fetcher(`/api/v1/delegate/sources/${encodeURIComponent(trimmed)}`, {
      method: 'GET',
      headers: { Accept: 'application/json' },
      authErrors: 'caller',
      suppressAccessDeniedToast: true,
      ...(options?.signal ? { signal: options.signal } : {}),
    });
  } catch (err) {
    if (err instanceof DOMException && err.name === 'AbortError') {
      throw err;
    }
    return { ok: false, kind: 'lookup_failed', message: SOURCE_LOOKUP_FAILED_COPY };
  }

  let payload: unknown = null;
  try {
    payload = await res.json();
  } catch {
    // Non-JSON or empty response body; handled below by status code.
  }

  if (res.ok) {
    if (!isValidSourceResponse(payload)) {
      return { ok: false, kind: 'lookup_failed', message: SOURCE_LOOKUP_FAILED_COPY };
    }
    // Enforce S7 missing-parent disclosure invariant defensively: never expose
    // parent/replyToMessageId unless verifiedLink === true.
    if (payload.kind === 'reply' && payload.verifiedLink !== true) {
      const sanitized: DelegateSourceResponse = { ...payload };
      delete sanitized.replyToMessageId;
      delete sanitized.parent;
      return { ok: true, source: sanitized };
    }
    return { ok: true, source: payload };
  }

  const code = readErrorCode(payload);
  if (res.status === 404) {
    if (code === 'experiment_disabled') {
      return { ok: false, kind: 'experiment_disabled', message: SOURCE_EXPERIMENT_DISABLED_COPY };
    }
    return { ok: false, kind: 'unavailable', message: SOURCE_UNAVAILABLE_COPY };
  }
  if (res.status === 410) {
    return { ok: false, kind: 'expired', message: SOURCE_EXPIRED_COPY };
  }
  if (res.status === 401) {
    return { ok: false, kind: 'unauthorized', message: SOURCE_UNAUTHORIZED_COPY };
  }
  if (res.status === 403) {
    return { ok: false, kind: 'forbidden', message: SOURCE_FORBIDDEN_COPY };
  }
  return { ok: false, kind: 'lookup_failed', message: SOURCE_LOOKUP_FAILED_COPY };
}
