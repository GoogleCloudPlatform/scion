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
 * Classifies the answer to `DELETE /api/v1/desktops/{id}` for both Delete
 * surfaces (project list and viewer).
 *
 * Removal is announced only for a validated terminal reply that names the
 * same desktop with `status: "deleted"` (including `already_deleted`). A
 * generic 404/410, a malformed or mismatched success and a lost reply never
 * establish removal. Capacity recovery is never inferred: neither the HTTP
 * status nor the per-call `capacity_released` flag is surfaced as a claim.
 */

import type { DesktopApiErrorBody } from './types.js';

export type DeleteOutcomeKind =
  /** Validated terminal reply: this call finished the delete. */
  | 'deleted'
  /** Validated terminal reply: the desktop had already been deleted. */
  | 'already_deleted'
  /** The Hub marked the desktop deleting but broker cleanup is unconfirmed. */
  | 'pending_cleanup'
  /** 401/403: the caller no longer has authority; mask and offer no retry. */
  | 'access_lost'
  /** Generic 404/410: cannot establish removal; mask without disclosing existence. */
  | 'not_confirmed'
  /** 2xx whose body is unreadable, malformed or names another desktop. */
  | 'invalid_response'
  /** The request or its reply was lost in transport. */
  | 'lost_reply'
  /** Any other refusal or server error; nothing is claimed. */
  | 'failed';

export interface DeleteOutcome {
  kind: DeleteOutcomeKind;
  status: number;
  code: string;
}

/** Hub codes for a delete that was recorded but whose broker teardown is unconfirmed. */
const PENDING_CLEANUP_CODES = new Set(['broker_teardown_failed', 'broker_absence_unconfirmed']);

async function readErrorCode(res: Response): Promise<string> {
  try {
    const body = (await res.json()) as DesktopApiErrorBody;
    return typeof body?.error?.code === 'string' ? body.error.code : '';
  } catch {
    return '';
  }
}

/** Classifies a received DELETE response for `desktopId`. */
export async function classifyDeleteResponse(
  res: Response,
  desktopId: string
): Promise<DeleteOutcome> {
  const status = res.status;
  if (res.ok) {
    let body: unknown;
    try {
      body = await res.json();
    } catch {
      return { kind: 'invalid_response', status, code: '' };
    }
    if (!body || typeof body !== 'object') {
      return { kind: 'invalid_response', status, code: '' };
    }
    const reply = body as Record<string, unknown>;
    if (
      reply.id !== desktopId ||
      reply.status !== 'deleted' ||
      typeof reply.already_deleted !== 'boolean'
    ) {
      return { kind: 'invalid_response', status, code: '' };
    }
    return { kind: reply.already_deleted ? 'already_deleted' : 'deleted', status, code: '' };
  }
  const code = await readErrorCode(res);
  if (status === 401 || status === 403) return { kind: 'access_lost', status, code };
  if (status === 404 || status === 410) return { kind: 'not_confirmed', status, code };
  if (PENDING_CLEANUP_CODES.has(code)) return { kind: 'pending_cleanup', status, code };
  return { kind: 'failed', status, code };
}

/** The outcome for a DELETE whose request or reply was lost in transport. */
export function lostReplyOutcome(): DeleteOutcome {
  return { kind: 'lost_reply', status: 0, code: '' };
}

/** True when the desktop is confirmed gone. */
export function isConfirmedDelete(kind: DeleteOutcomeKind): boolean {
  return kind === 'deleted' || kind === 'already_deleted';
}

/** True when the surface must hide the desktop's content and stop input now. */
export function masksDesktop(kind: DeleteOutcomeKind): boolean {
  return kind === 'access_lost' || kind === 'not_confirmed';
}

/**
 * True when an explicit Retry Delete against the same desktop may be offered.
 * The surface additionally offers it only while the caller still holds
 * Owner/Admin authority.
 */
export function offersDeleteRetry(kind: DeleteOutcomeKind): boolean {
  return (
    kind === 'pending_cleanup' ||
    kind === 'invalid_response' ||
    kind === 'lost_reply' ||
    kind === 'failed'
  );
}

/**
 * User-facing copy for an outcome. Masking outcomes never name the desktop,
 * and no outcome claims that capacity was returned.
 */
export function deleteOutcomeMessage(kind: DeleteOutcomeKind, name: string): string {
  switch (kind) {
    case 'deleted':
      return `Deleted desktop "${name}".`;
    case 'already_deleted':
      return `Desktop "${name}" was already deleted.`;
    case 'pending_cleanup':
      return `Delete of "${name}" started, but cleanup is still pending. Retry Delete to finish it.`;
    case 'access_lost':
      return 'You no longer have access to this desktop.';
    case 'not_confirmed':
      return 'Deletion could not be confirmed, and this desktop is not available to you.';
    case 'invalid_response':
      return `The reply to Delete "${name}" could not be verified. Retry Delete to confirm.`;
    case 'lost_reply':
      return `The reply to Delete "${name}" was lost, so it may not be deleted. Retry Delete to confirm.`;
    case 'failed':
    default:
      return `Desktop "${name}" could not be deleted. Retry Delete.`;
  }
}
