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
import { fetchChatDMsWithRetry } from './chat-list-cache.js';
import type { ChatDMListEntry } from './chat-unread-dms.js';

export const LAST_THREAD_ERROR_MESSAGE = 'A project needs at least one active thread.';
export const CONVERSATION_DELETED_TOAST = 'This conversation was deleted.';
export const ARCHIVED_BANNER_TEXT =
  'This conversation is archived. Sending a message will unarchive it.';

export const BULK_DEFAULT_INACTIVE_DAYS = 90;
export const BULK_MIN_INACTIVE_DAYS = 1;
export const BULK_MAX_INACTIVE_DAYS = 36500;
export const BULK_DEFAULT_LIMIT = 100;
export const BULK_MAX_LIMIT = 500;

export type BulkLifecycleAction = 'archive' | 'delete';
export type BulkLifecycleKind = 'direct' | 'group';
export type BulkLifecyclePeerKind = 'agent' | 'user' | 'any';
export type BulkLifecycleItemStatus =
  | 'would_delete'
  | 'deleted'
  | 'would_archive'
  | 'archived'
  | 'skipped'
  | 'error';

export interface BulkLifecyclePeer {
  kind: 'agent' | 'user';
  id: string;
  name?: string;
}

export interface BulkLifecycleItem {
  conversationId: string;
  kind: BulkLifecycleKind;
  key: string;
  peer?: BulkLifecyclePeer | null;
  projectId?: string | null;
  displayName: string;
  lastActivityAt: string;
  archivedAt?: string | null;
  status: BulkLifecycleItemStatus;
  reason?: string | null;
}

export interface BulkLifecycleRequest {
  action: BulkLifecycleAction;
  inactiveDays?: number;
  inactiveBefore?: string;
  kinds: BulkLifecycleKind[];
  peerKind?: BulkLifecyclePeerKind;
  projectId?: string;
  includeArchived?: boolean;
  dryRun: boolean;
  limit?: number;
}

export interface BulkLifecycleResponse {
  dryRun: boolean;
  action: BulkLifecycleAction;
  inactiveBefore: string;
  items: BulkLifecycleItem[];
  truncated: boolean;
}

export type BulkLifecycleApiResult =
  | { ok: true; status: number; data: BulkLifecycleResponse }
  | { ok: false; status: number; errorCode?: string; errorMessage: string };

export interface BulkStatusCounts {
  wouldArchive: number;
  wouldDelete: number;
  archived: number;
  deleted: number;
  skipped: number;
  error: number;
  actionable: number;
}

export interface BulkExecutionResult {
  ok: boolean;
  action: BulkLifecycleAction;
  inactiveBefore: string;
  items: BulkLifecycleItem[];
  truncated: boolean;
  stoppedWithErrors: boolean;
  pagesFetched: number;
  errorMessage?: string;
}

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
    const res = await fetchChatDMsWithRetry('/api/v1/chat/dms?archived=include');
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

/**
 * Validate the inactivity-days input (integer in 1..36500, matching server validation).
 */
export function validateInactiveDays(
  raw: string | number
): { valid: true; days: number } | { valid: false; error: string } {
  const str = typeof raw === 'number' ? String(raw) : raw.trim();
  if (!str || !/^\d+$/.test(str)) {
    return {
      valid: false,
      error: `Enter a whole number of days between ${BULK_MIN_INACTIVE_DAYS} and ${BULK_MAX_INACTIVE_DAYS}.`,
    };
  }
  const days = Number.parseInt(str, 10);
  if (
    !Number.isSafeInteger(days) ||
    days < BULK_MIN_INACTIVE_DAYS ||
    days > BULK_MAX_INACTIVE_DAYS
  ) {
    return {
      valid: false,
      error: `Inactivity days must be between ${BULK_MIN_INACTIVE_DAYS} and ${BULK_MAX_INACTIVE_DAYS}.`,
    };
  }
  return { valid: true, days };
}

/** Human-readable explanation for a bulk item's skip/error reason code. */
export function explainBulkReason(reason: string | null | undefined): string {
  switch (reason) {
    case 'last_thread':
      return LAST_THREAD_ERROR_MESSAGE;
    case 'became_active':
      return 'Became active after preview.';
    case 'forbidden':
      return 'Permission denied.';
    case 'not_found':
      return 'Conversation no longer exists.';
    case 'internal_error':
      return 'Server error while processing conversation.';
    default:
      return reason ? reason.replace(/_/g, ' ') : '';
  }
}

/** Count items per bulk lifecycle status. */
export function countBulkStatuses(items: readonly BulkLifecycleItem[]): BulkStatusCounts {
  const counts: BulkStatusCounts = {
    wouldArchive: 0,
    wouldDelete: 0,
    archived: 0,
    deleted: 0,
    skipped: 0,
    error: 0,
    actionable: 0,
  };
  for (const item of items) {
    switch (item.status) {
      case 'would_archive':
        counts.wouldArchive++;
        counts.actionable++;
        break;
      case 'would_delete':
        counts.wouldDelete++;
        counts.actionable++;
        break;
      case 'archived':
        counts.archived++;
        break;
      case 'deleted':
        counts.deleted++;
        break;
      case 'skipped':
        counts.skipped++;
        break;
      case 'error':
        counts.error++;
        break;
    }
  }
  return counts;
}

/** Call POST /api/v1/conversations/bulk for a single dry-run or execution page. */
export async function bulkConversationLifecycle(
  req: BulkLifecycleRequest
): Promise<BulkLifecycleApiResult> {
  const payload: Record<string, unknown> = {
    action: req.action,
    kinds: req.kinds,
    dryRun: req.dryRun,
  };
  if (req.inactiveBefore !== undefined) {
    payload.inactiveBefore = req.inactiveBefore;
  } else if (req.inactiveDays !== undefined) {
    payload.inactiveDays = req.inactiveDays;
  }
  if (req.peerKind !== undefined && req.kinds.includes('direct')) {
    payload.peerKind = req.peerKind;
  }
  if (req.projectId && req.kinds.includes('group')) {
    payload.projectId = req.projectId;
  }
  if (req.action === 'delete' && req.includeArchived !== undefined) {
    payload.includeArchived = req.includeArchived;
  }
  if (req.limit !== undefined) {
    payload.limit = req.limit;
  }

  const res = await apiFetch('/api/v1/conversations/bulk', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(payload),
  });
  if (!res.ok) {
    const err = await parseApiError(res, 'Bulk conversation cleanup failed');
    return {
      ok: false,
      status: res.status,
      errorCode: err.code,
      errorMessage: err.message,
    };
  }
  const data = (await res.json()) as BulkLifecycleResponse;
  return {
    ok: true,
    status: res.status,
    data: {
      ...data,
      items: Array.isArray(data.items) ? data.items : [],
      truncated: Boolean(data.truncated),
    },
  };
}

/**
 * Execute a bulk archive/delete using the preview's resolved `inactiveBefore`,
 * paging while `truncated` is true and at least one conversation was mutated on
 * the page. Deduplicates items by `conversationId || key` (preserving order and
 * keeping the latest status) so persistent skips or errors are never
 * double-counted.
 */
export async function executeBulkConversationLifecycle(
  req: Omit<BulkLifecycleRequest, 'dryRun' | 'inactiveDays'> & { inactiveBefore: string },
  opts?: {
    /** Known candidate keys for page 1 (from the preview) to suppress local delete toasts before page 1 runs. */
    initialPageKeys?: readonly string[];
    /** Called before each execute page with the exact keys about to be acted on (delete mode). */
    onBeforePage?: (keys: string[], pageNumber: number) => void;
    /** Called after each execute page settles (even on error) with the same keys passed to `onBeforePage`. */
    onAfterPage?: (keys: string[], pageNumber: number) => void;
    onPage?: (page: BulkLifecycleResponse, pageNumber: number) => void;
  }
): Promise<BulkExecutionResult> {
  const itemOrder: string[] = [];
  const itemsById = new Map<string, BulkLifecycleItem>();
  let lastTruncated = false;
  let stoppedWithErrors = false;
  let pagesFetched = 0;

  while (true) {
    pagesFetched++;

    let pageKeys: string[] = [];
    if (req.action === 'delete' && opts?.onBeforePage) {
      if (pagesFetched === 1 && opts.initialPageKeys) {
        pageKeys = [...opts.initialPageKeys];
      } else {
        const peek = await bulkConversationLifecycle({ ...req, dryRun: true });
        if (!peek.ok) {
          return {
            ok: false,
            action: req.action,
            inactiveBefore: req.inactiveBefore,
            items: itemOrder.map((id) => itemsById.get(id)!),
            truncated: lastTruncated,
            stoppedWithErrors,
            pagesFetched,
            errorMessage: peek.errorMessage,
          };
        }
        pageKeys = peek.data.items
          .filter((i) => i.status === 'would_delete')
          .map((i) => i.key)
          .filter(Boolean);
      }
      if (pageKeys.length > 0) {
        opts.onBeforePage(pageKeys, pagesFetched);
      }
    }

    let res: BulkLifecycleApiResult;
    try {
      res = await bulkConversationLifecycle({
        ...req,
        dryRun: false,
      });
    } finally {
      if (pageKeys.length > 0) {
        opts?.onAfterPage?.(pageKeys, pagesFetched);
      }
    }

    if (!res.ok) {
      return {
        ok: false,
        action: req.action,
        inactiveBefore: req.inactiveBefore,
        items: itemOrder.map((id) => itemsById.get(id)!),
        truncated: lastTruncated,
        stoppedWithErrors,
        pagesFetched,
        errorMessage: res.errorMessage,
      };
    }

    const page = res.data;
    let mutated = 0;
    let pageHasErrors = false;
    for (const item of page.items) {
      const id = item.conversationId || item.key;
      if (!itemsById.has(id)) {
        itemOrder.push(id);
      }
      itemsById.set(id, item);
      if (item.status === 'deleted' || item.status === 'archived') {
        mutated++;
      } else if (item.status === 'error') {
        pageHasErrors = true;
      }
    }
    lastTruncated = page.truncated;
    opts?.onPage?.(page, pagesFetched);

    if (!page.truncated || mutated === 0) {
      if (page.truncated && mutated === 0 && pageHasErrors) {
        stoppedWithErrors = true;
      }
      break;
    }
  }

  return {
    ok: true,
    action: req.action,
    inactiveBefore: req.inactiveBefore,
    items: itemOrder.map((id) => itemsById.get(id)!),
    truncated: lastTruncated,
    stoppedWithErrors,
    pagesFetched,
  };
}
