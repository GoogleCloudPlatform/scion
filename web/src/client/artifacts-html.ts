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
 * HTTP client and SSE helper for interactive HTML artifact discussions
 * (/api/v1/artifacts/{id}/html-discussion, ptone/scion#11659).
 */

import { apiFetch } from './api.js';

export interface HTMLAnchorPoint {
  x: number;
  y: number;
}

export interface HTMLAnchor {
  kind: string;
  file: string;
  tag?: string | undefined;
  label?: string | undefined;
  excerpt?: string | undefined;
  elementPath?: number[] | undefined;
  point?: HTMLAnchorPoint | undefined;
  quote?: string | undefined;
  prefix?: string | undefined;
  suffix?: string | undefined;
  startOffset?: number | undefined;
  endOffset?: number | undefined;
  quoteConsent?: boolean | undefined;
}

export interface HTMLReviewTarget {
  tag: string;
  file: string;
  label: string;
  dynamic?: boolean;
}

export interface HTMLMention {
  kind: string;
  ref: string;
  start: number;
  end: number;
  displayName?: string | undefined;
}

export interface HTMLPresenceParticipant {
  displayName: string;
  versions: number[];
}

export interface HTMLPresenceResponse {
  artifactId: string;
  participants: HTMLPresenceParticipant[];
}

export interface HTMLPresencePutResponse {
  viewedSeq: number;
  expiresAt: string;
  ttlSeconds: number;
}

export interface HTMLAllowedActions {
  canComment: boolean;
  canSubmit: boolean;
  canClose: boolean;
}

export interface HTMLCommentDTO {
  id: string;
  threadId: string;
  ordinal: number;
  replyToId?: string;
  startedSeq: number;
  viewedSeq: number;
  authorKind: string;
  authorRef: string;
  authorDisplayName?: string;
  body: string;
  mentions: HTMLMention[];
  composedAt: string;
  postedAt: string;
}

export interface HTMLThreadSummaryDTO {
  id: string;
  originalSeq: number;
  anchor: HTMLAnchor;
  followingTag?: string;
  followingFromSeq?: number;
  state: 'open' | 'closed';
  attachment: 'attached' | 'detached';
  detachReason?: string;
  rev: number;
  lastActivityAt: string;
  closedByKind?: string;
  closedByRef?: string;
  closedAt?: string;
  canClose?: boolean;
  replyCount: number;
  root: HTMLCommentDTO;
}

export interface HTMLDiscussionResponse {
  artifactId: string;
  revision: number;
  currentSeq: number;
  viewedSeq: number;
  allowedActions: HTMLAllowedActions;
  targets: HTMLReviewTarget[];
  threads: HTMLThreadSummaryDTO[];
  nextCursor?: string;
}

export interface HTMLThreadDetailResponse {
  artifactId: string;
  revision: number;
  currentSeq: number;
  viewedSeq: number;
  id: string;
  originalSeq: number;
  anchor: HTMLAnchor;
  followingTag?: string;
  followingFromSeq?: number;
  linkedByKind?: string;
  linkedByRef?: string;
  state: 'open' | 'closed';
  attachment: 'attached' | 'detached';
  detachReason?: string;
  rev: number;
  lastActivityAt: string;
  closedByKind?: string;
  closedByRef?: string;
  closedAt?: string;
  canClose?: boolean;
  comments: HTMLCommentDTO[];
  hasMore: boolean;
}

export interface PatchHTMLThreadResponse {
  artifactId: string;
  revision: number;
  id: string;
  originalSeq: number;
  anchor: HTMLAnchor;
  followingTag?: string;
  followingFromSeq?: number;
  state: 'open' | 'closed';
  rev: number;
  lastActivityAt: string;
  closedByKind?: string;
  closedByRef?: string;
  closedAt?: string;
  canClose?: boolean;
}

export interface HTMLPendingItem {
  id: string;
  artifactId: string;
  startedSeq: number;
  initialAnchor: HTMLAnchor;
  viewedSeq: number;
  rev: number;
  anchor?: HTMLAnchor;
  threadId?: string;
  replyToId?: string;
  body: string;
  mentions: HTMLMention[];
  matchStatus?: 'matched' | 'detached' | 'thread_closed';
  currentTargetLabel?: string;
  currentTargetFile?: string;
  createdAt: string;
  updatedAt: string;
  expiresAt: string;
}

export interface HTMLSubmitConflict {
  itemId: string;
  code: string;
  message: string;
  storedRev?: number;
  currentSeq?: number;
  threadId?: string;
}

export interface HTMLPendingListResponse {
  artifactId: string;
  currentSeq: number;
  items: HTMLPendingItem[];
}

export interface CreateHTMLPendingRequest {
  operationId: string;
  viewedSeq: number;
  anchor?: HTMLAnchor;
  threadId?: string;
  replyToId?: string;
  body: string;
  mentions?: HTMLMention[];
}

export interface SubmitHTMLDiscussionRequest {
  operationId: string;
  viewedSeq: number;
  expectedCurrentSeq: number;
  items: Array<{ id: string; expectedRev: number; checkedAgainstSeq?: number }>;
}

export interface SubmitHTMLDiscussionResponse {
  commentIds: string[];
  threadIds: string[];
  revision: number;
  viewedSeq: number;
  delivery: string;
  replayed?: boolean;
}

export interface HTMLChangeEvent {
  type: 'init' | 'revision' | 'publication' | 'revoked';
  revision?: number | undefined;
  currentSeq?: number | undefined;
  reason?: string | undefined;
}

export class HTMLDiscussionAPIError extends Error {
  readonly status: number;
  readonly code: string;
  readonly currentSeq?: number | undefined;
  readonly itemId?: string | undefined;
  readonly storedRev?: number | undefined;
  readonly conflicts?: HTMLSubmitConflict[] | undefined;

  constructor(
    status: number,
    code: string,
    message: string,
    opts?: {
      currentSeq?: number | undefined;
      itemId?: string | undefined;
      storedRev?: number | undefined;
      conflicts?: HTMLSubmitConflict[] | undefined;
    }
  ) {
    super(message);
    this.name = 'HTMLDiscussionAPIError';
    this.status = status;
    this.code = code;
    this.currentSeq = opts?.currentSeq;
    this.itemId = opts?.itemId;
    this.storedRev = opts?.storedRev;
    this.conflicts = opts?.conflicts;
  }
}

async function parseJSON<T>(res: Response): Promise<T> {
  if (!res.ok) {
    let code = 'request_failed';
    let message = `Request failed (${res.status})`;
    let currentSeq: number | undefined;
    let itemId: string | undefined;
    let storedRev: number | undefined;
    let conflicts: HTMLSubmitConflict[] | undefined;
    try {
      const data = (await res.json()) as {
        error?: string | { code?: string; message?: string };
        message?: string;
        currentSeq?: number;
        itemId?: string;
        storedRev?: number;
        conflicts?: HTMLSubmitConflict[];
      };
      if (typeof data.error === 'string') {
        code = data.error;
        if (data.message) message = data.message;
      } else if (data.error && typeof data.error === 'object') {
        if (data.error.code) code = data.error.code;
        if (data.error.message) message = data.error.message;
      }
      if (typeof data.currentSeq === 'number') currentSeq = data.currentSeq;
      if (typeof data.itemId === 'string') itemId = data.itemId;
      if (typeof data.storedRev === 'number') storedRev = data.storedRev;
      if (Array.isArray(data.conflicts)) conflicts = data.conflicts;
    } catch {
      // ignore non-JSON error body
    }
    throw new HTMLDiscussionAPIError(res.status, code, message, {
      currentSeq,
      itemId,
      storedRev,
      conflicts,
    });
  }
  return (await res.json()) as T;
}

function basePath(artifactId: string): string {
  return `/api/v1/artifacts/${encodeURIComponent(artifactId)}/html-discussion`;
}

export async function getHTMLDiscussion(
  artifactId: string,
  versionSeq?: number,
  opts?: {
    state?: 'open' | 'closed' | 'all';
    location?: 'all' | 'attached' | 'detached';
    mine?: boolean;
  }
): Promise<HTMLDiscussionResponse> {
  const q = new URLSearchParams();
  if (versionSeq && versionSeq > 0) q.set('version', String(versionSeq));
  if (opts?.state) q.set('state', opts.state);
  if (opts?.location) q.set('location', opts.location);
  if (opts?.mine) q.set('mine', '1');
  const qs = q.toString();
  const res = await apiFetch(`${basePath(artifactId)}${qs ? `?${qs}` : ''}`);
  return parseJSON<HTMLDiscussionResponse>(res);
}

export async function getHTMLThread(
  artifactId: string,
  threadId: string,
  versionSeq?: number
): Promise<HTMLThreadDetailResponse> {
  const q = new URLSearchParams();
  if (versionSeq && versionSeq > 0) q.set('version', String(versionSeq));
  const qs = q.toString();
  const res = await apiFetch(
    `${basePath(artifactId)}/threads/${encodeURIComponent(threadId)}${qs ? `?${qs}` : ''}`
  );
  return parseJSON<HTMLThreadDetailResponse>(res);
}

export async function listHTMLPending(
  artifactId: string,
  versionSeq?: number
): Promise<HTMLPendingListResponse> {
  const q = new URLSearchParams();
  if (versionSeq && versionSeq > 0) q.set('version', String(versionSeq));
  const qs = q.toString();
  const res = await apiFetch(`${basePath(artifactId)}/pending${qs ? `?${qs}` : ''}`);
  return parseJSON<HTMLPendingListResponse>(res);
}

export async function createHTMLPending(
  artifactId: string,
  req: CreateHTMLPendingRequest
): Promise<HTMLPendingItem> {
  const res = await apiFetch(`${basePath(artifactId)}/pending`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  });
  return parseJSON<HTMLPendingItem>(res);
}

export async function updateHTMLPending(
  artifactId: string,
  itemId: string,
  expectedRev: number,
  body: string,
  opts?: { viewedSeq?: number; excerpt?: string; mentions?: HTMLMention[] }
): Promise<HTMLPendingItem> {
  const payload: Record<string, unknown> = { expectedRev, body };
  if (opts?.viewedSeq !== undefined) payload.viewedSeq = opts.viewedSeq;
  if (opts?.excerpt !== undefined) payload.excerpt = opts.excerpt;
  if (opts?.mentions !== undefined) payload.mentions = opts.mentions;
  const res = await apiFetch(`${basePath(artifactId)}/pending/${encodeURIComponent(itemId)}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(payload),
  });
  return parseJSON<HTMLPendingItem>(res);
}

export async function getHTMLPresence(artifactId: string): Promise<HTMLPresenceResponse> {
  const res = await apiFetch(`${basePath(artifactId)}/presence`);
  return parseJSON<HTMLPresenceResponse>(res);
}

export async function putHTMLPresence(
  artifactId: string,
  tabId: string,
  viewedSeq: number
): Promise<HTMLPresencePutResponse> {
  const res = await apiFetch(`${basePath(artifactId)}/presence/${encodeURIComponent(tabId)}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ viewedSeq }),
  });
  return parseJSON<HTMLPresencePutResponse>(res);
}

export async function deleteHTMLPresence(
  artifactId: string,
  tabId: string,
  opts?: { keepalive?: boolean }
): Promise<void> {
  const init: RequestInit = { method: 'DELETE' };
  if (opts?.keepalive) {
    init.keepalive = true;
  }
  const res = await apiFetch(`${basePath(artifactId)}/presence/${encodeURIComponent(tabId)}`, init);
  if (!res.ok && res.status !== 204) {
    await parseJSON<unknown>(res);
  }
}

/**
 * Generates a fresh 128-bit random base64url tab ID (22 characters, matching
 * server-side sessionIDPattern ^[A-Za-z0-9_-]{22,64}$).
 */
export function generateHTMLPresenceTabID(): string {
  const bytes = new Uint8Array(16);
  if (typeof crypto !== 'undefined' && typeof crypto.getRandomValues === 'function') {
    crypto.getRandomValues(bytes);
  } else {
    for (let i = 0; i < bytes.length; i++) {
      bytes[i] = Math.floor(Math.random() * 256);
    }
  }
  let bin = '';
  for (const b of bytes) {
    bin += String.fromCharCode(b);
  }
  return btoa(bin).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
}

/** Converts a JS UTF-16 code-unit index in `text` to a Unicode scalar offset. */
export function utf16ToScalarOffset(text: string, utf16Index: number): number {
  const clamped = Math.max(0, Math.min(utf16Index, text.length));
  let scalars = 0;
  let i = 0;
  while (i < clamped) {
    const cp = text.codePointAt(i);
    if (cp === undefined) break;
    i += cp > 0xffff ? 2 : 1;
    scalars++;
  }
  return scalars;
}

/** Converts a Unicode scalar offset in `text` to a JS UTF-16 code-unit index. */
export function scalarToUtf16Offset(text: string, scalarOffset: number): number {
  if (scalarOffset <= 0) return 0;
  let scalars = 0;
  let i = 0;
  while (i < text.length && scalars < scalarOffset) {
    const cp = text.codePointAt(i);
    if (cp === undefined) break;
    i += cp > 0xffff ? 2 : 1;
    scalars++;
  }
  return i;
}

export async function deleteHTMLPending(
  artifactId: string,
  itemId: string,
  expectedRev: number
): Promise<void> {
  const res = await apiFetch(
    `${basePath(artifactId)}/pending/${encodeURIComponent(itemId)}?expectedRev=${encodeURIComponent(String(expectedRev))}`,
    { method: 'DELETE' }
  );
  if (!res.ok && res.status !== 204) {
    await parseJSON<unknown>(res);
  }
}

export async function discardHTMLPending(
  artifactId: string,
  items: Array<{ id: string; expectedRev: number }>
): Promise<void> {
  const res = await apiFetch(`${basePath(artifactId)}/pending/discard`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ items }),
  });
  if (!res.ok && res.status !== 204) {
    await parseJSON<unknown>(res);
  }
}

export async function patchHTMLThreadState(
  artifactId: string,
  threadId: string,
  expectedRev: number,
  state: 'open' | 'closed'
): Promise<PatchHTMLThreadResponse> {
  const res = await apiFetch(`${basePath(artifactId)}/threads/${encodeURIComponent(threadId)}`, {
    method: 'PATCH',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ expectedRev, state }),
  });
  return parseJSON<PatchHTMLThreadResponse>(res);
}

export async function submitHTMLDiscussion(
  artifactId: string,
  req: SubmitHTMLDiscussionRequest
): Promise<SubmitHTMLDiscussionResponse> {
  const res = await apiFetch(`${basePath(artifactId)}/submit`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  });
  return parseJSON<SubmitHTMLDiscussionResponse>(res);
}

export interface HTMLChangesSubscription {
  close(): void;
}

export function subscribeHTMLDiscussionChanges(
  artifactId: string,
  afterRevision: number,
  onEvent: (ev: HTMLChangeEvent) => void,
  onError?: () => void
): HTMLChangesSubscription {
  if (typeof EventSource === 'undefined') {
    onError?.();
    return { close: () => undefined };
  }
  const url = `${basePath(artifactId)}/changes?after=${encodeURIComponent(String(afterRevision))}`;
  const es = new EventSource(url, { withCredentials: true });
  let closed = false;

  const handle =
    (type: HTMLChangeEvent['type']) =>
    (e: Event): void => {
      if (closed) return;
      const me = e as MessageEvent<string>;
      try {
        const data = JSON.parse(me.data || '{}') as {
          revision?: number;
          currentSeq?: number;
          reason?: string;
        };
        onEvent({
          type,
          revision: data.revision,
          currentSeq: data.currentSeq,
          reason: data.reason,
        });
      } catch {
        // ignore malformed frame
      }
    };

  es.addEventListener('init', handle('init'));
  es.addEventListener('revision', handle('revision'));
  es.addEventListener('publication', handle('publication'));
  es.addEventListener('revoked', handle('revoked'));
  es.onerror = (): void => {
    if (!closed) {
      onError?.();
    }
  };

  return {
    close(): void {
      closed = true;
      es.close();
    },
  };
}
