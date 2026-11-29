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
 * Canonical conversation lifecycle helpers for the web chat UI
 * (`hub.conversation_lifecycle`, ptone/scion#9841).
 */

import { apiFetch, parseApiError } from './api.js';
import type { ChatDMListEntry } from './chat-unread-dms.js';

export const LAST_THREAD_ERROR_MESSAGE = 'A project needs at least one active thread.';
export const CONVERSATION_DELETED_TOAST = 'This conversation was deleted.';
export const ARCHIVED_BANNER_TEXT =
  'This conversation is archived. Sending a message will unarchive it.';

export interface DMConversationMeta {
  conversationId?: string;
  archivedAt?: string;
}

export interface LookupDMMetaOptions {
  /** Active DMs already held in memory (from `/api/v1/chat/dms`). */
  activeDMs?: readonly ChatDMListEntry[];
  /** Archived DMs already held in memory (from `/api/v1/chat/dms?archived=only`). */
  archivedDMs?: readonly ChatDMListEntry[];
  /** Whether `archivedDMs` has been loaded from the server at least once. */
  archivedDMsLoaded?: boolean;
  /**
   * When true, a match in `activeDMs` without `conversationId` still triggers
   * a server lookup so callers that need a UUID (archive/unarchive/delete) can
   * resolve it.
   */
  requireConversationId?: boolean;
}

function metaFromEntry(entry: ChatDMListEntry): DMConversationMeta {
  const meta: DMConversationMeta = {};
  if (entry.conversationId) meta.conversationId = entry.conversationId;
  if (entry.archivedAt) meta.archivedAt = entry.archivedAt;
  return meta;
}

/**
 * Resolve a DM's `conversationId` and `archivedAt` from in-memory active /
 * archived lists first, falling back to a single `GET /api/v1/chat/dms?archived=include`
 * lookup when not found locally.
 */
export async function lookupDMConversationMeta(
  conversationKey: string,
  opts: LookupDMMetaOptions = {}
): Promise<DMConversationMeta | null> {
  if (!conversationKey) return null;
  const archivedMatch = opts.archivedDMs?.find((d) => d.conversationKey === conversationKey);
  if (archivedMatch && (!opts.requireConversationId || archivedMatch.conversationId)) {
    return metaFromEntry(archivedMatch);
  }
  const activeMatch = opts.activeDMs?.find((d) => d.conversationKey === conversationKey);
  if (activeMatch && (!opts.requireConversationId || activeMatch.conversationId)) {
    return metaFromEntry(activeMatch);
  }
  if (opts.archivedDMsLoaded && !opts.requireConversationId) {
    return null;
  }
  try {
    const res = await apiFetch('/api/v1/chat/dms?archived=include');
    if (!res.ok) return null;
    const body = (await res.json()) as { dms?: ChatDMListEntry[] };
    const match = (body.dms ?? []).find((d) => d.conversationKey === conversationKey);
    return match ? metaFromEntry(match) : null;
  } catch {
    return null;
  }
}

export interface LifecycleResult {
  ok: boolean;
  status: number;
  alreadyDeleted?: boolean;
  archivedAt?: string;
  errorCode?: string;
  errorMessage?: string;
}

/** Confirmation message when deleting a native DM (design §3.7). */
export function dmDeleteConfirmMessage(peerName: string, peerKind: 'user' | 'agent'): string {
  const name = peerName.trim() || (peerKind === 'agent' ? 'this agent' : 'this user');
  if (peerKind === 'user') {
    return `Delete your conversation with ${name}? It's also removed for ${name}. This can't be undone.`;
  }
  return `Delete your conversation with ${name}? It's removed for everyone in it. This can't be undone.`;
}

/** Whether a lifecycle response indicates the project's last active thread was protected. */
export function isLastThreadError(status: number, code: string): boolean {
  return status === 409 && code === 'last_thread';
}

/** Archive a conversation via POST /api/v1/conversations/{id}/archive. */
export async function archiveConversation(conversationId: string): Promise<LifecycleResult> {
  const res = await apiFetch(
    `/api/v1/conversations/${encodeURIComponent(conversationId)}/archive`,
    { method: 'POST' }
  );
  if (!res.ok) {
    const err = await parseApiError(res, 'Failed to archive conversation');
    return {
      ok: false,
      status: res.status,
      errorCode: err.code,
      errorMessage: isLastThreadError(res.status, err.code)
        ? LAST_THREAD_ERROR_MESSAGE
        : err.message,
    };
  }
  const body = (await res.json().catch(() => ({}))) as {
    conversation?: { archivedAt?: string };
  };
  const result: LifecycleResult = { ok: true, status: res.status };
  if (body.conversation?.archivedAt) {
    result.archivedAt = body.conversation.archivedAt;
  }
  return result;
}

/** Unarchive a conversation via POST /api/v1/conversations/{id}/unarchive. */
export async function unarchiveConversation(conversationId: string): Promise<LifecycleResult> {
  const res = await apiFetch(
    `/api/v1/conversations/${encodeURIComponent(conversationId)}/unarchive`,
    { method: 'POST' }
  );
  if (!res.ok) {
    const err = await parseApiError(res, 'Failed to unarchive conversation');
    return {
      ok: false,
      status: res.status,
      errorCode: err.code,
      errorMessage: err.message,
    };
  }
  return { ok: true, status: res.status };
}

/**
 * Delete a conversation via DELETE /api/v1/conversations/{id}.
 *
 * A 404 (for example when a concurrent delete already removed the conversation)
 * is reported as `ok: true, alreadyDeleted: true` so the UI removes the row
 * cleanly without showing a spurious error.
 */
export async function deleteConversation(conversationId: string): Promise<LifecycleResult> {
  const res = await apiFetch(`/api/v1/conversations/${encodeURIComponent(conversationId)}`, {
    method: 'DELETE',
  });
  if (res.status === 404) {
    return { ok: true, status: 404, alreadyDeleted: true };
  }
  if (!res.ok) {
    const err = await parseApiError(res, 'Failed to delete conversation');
    return {
      ok: false,
      status: res.status,
      errorCode: err.code,
      errorMessage: isLastThreadError(res.status, err.code)
        ? LAST_THREAD_ERROR_MESSAGE
        : err.message,
    };
  }
  return { ok: true, status: res.status };
}
