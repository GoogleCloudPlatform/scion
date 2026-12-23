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
 * Typed REST client for Voice Mode sparse long-term user memory
 * (`/api/v1/voice/memory*`, ptone/scion#12551).
 *
 * Lazy-only module: never imported from `main.ts`, `state.ts`, `login.ts`,
 * or `home.ts` so `assets/main.js` stays within its bundle budget.
 */

import { apiFetch } from './api.js';

export type VoiceMemoryKind = 'alias' | 'preference' | 'fact';
export type VoiceMemoryScope = 'global' | 'project';
export type VoiceMemoryRefKind = 'none' | 'project' | 'agent';
export type VoiceMemorySourceKind = 'voice_confirmed' | 'web_manual';
export type VoiceMemoryAccessStatus = 'active' | 'inaccessible';

export interface VoiceMemoryEntry {
  readonly id: string;
  readonly scope: VoiceMemoryScope;
  readonly project_id?: string;
  readonly project_label?: string;
  readonly scope_label: string;
  readonly kind: VoiceMemoryKind;
  readonly key: string;
  readonly value: string;
  readonly display_text: string;
  readonly ref_kind: VoiceMemoryRefKind;
  readonly ref_id?: string;
  readonly ref_label?: string;
  readonly source_kind: VoiceMemorySourceKind;
  readonly pinned: boolean;
  readonly expires_at?: string;
  readonly revision: number;
  readonly access_status: VoiceMemoryAccessStatus;
  readonly created_at: string;
  readonly updated_at: string;
}

export interface VoiceMemoryListResponse {
  readonly memory_version: number;
  readonly paused: boolean;
  readonly paused_at?: string;
  readonly limit: number;
  readonly startup_limit: number;
  readonly entries: readonly VoiceMemoryEntry[];
}

export interface VoiceMemoryMutationResponse {
  readonly entry: VoiceMemoryEntry;
  readonly memory_version: number;
}

export interface VoiceMemoryDeleteResponse {
  readonly deleted_id: string;
  readonly memory_version: number;
}

export interface VoiceMemoryClearResponse {
  readonly deleted_count: number;
  readonly memory_version: number;
}

export interface VoiceMemoryPauseResponse {
  readonly paused: boolean;
  readonly paused_at?: string;
  readonly memory_version: number;
}

export interface CreateVoiceMemoryInput {
  readonly kind: VoiceMemoryKind;
  readonly key: string;
  readonly value: string;
  readonly display_text: string;
  readonly scope: VoiceMemoryScope;
  readonly project_id?: string;
  readonly ref_kind?: VoiceMemoryRefKind;
  readonly ref_id?: string;
  readonly pinned?: boolean;
  readonly expires_at?: string;
  readonly proposal_id?: string;
  readonly proposal_memory_version?: number;
  readonly replace_entry_id?: string;
  readonly replace_revision?: number;
}

export interface UpdateVoiceMemoryInput {
  readonly expected_revision: number;
  readonly key?: string;
  readonly value?: string;
  readonly display_text?: string;
  readonly scope?: VoiceMemoryScope;
  readonly project_id?: string;
  readonly ref_kind?: VoiceMemoryRefKind;
  readonly ref_id?: string;
  readonly pinned?: boolean;
  readonly expires_at?: string;
  readonly clear_expires_at?: boolean;
}

export type VoiceMemoryErrorCode =
  | 'proposal_invalidated'
  | 'memory_paused'
  | 'memory_limit_reached'
  | 'memory_duplicate_key'
  | 'version_conflict'
  | 'not_found'
  | 'replace_target_not_found'
  | 'project_unavailable'
  | 'target_unavailable'
  | 'invalid_memory_entry'
  | 'memory_unavailable'
  | 'experiment_disabled'
  | 'invalid_request'
  | 'unknown';

const KNOWN_ERROR_CODES = new Set<string>([
  'proposal_invalidated',
  'memory_paused',
  'memory_limit_reached',
  'memory_duplicate_key',
  'version_conflict',
  'not_found',
  'replace_target_not_found',
  'project_unavailable',
  'target_unavailable',
  'invalid_memory_entry',
  'memory_unavailable',
  'experiment_disabled',
  'invalid_request',
]);

export interface VoiceMemoryApiErrorOptions {
  readonly status: number;
  readonly code: VoiceMemoryErrorCode;
  readonly message: string;
  readonly entries?: readonly VoiceMemoryEntry[];
  readonly existingEntry?: VoiceMemoryEntry;
  readonly currentEntry?: VoiceMemoryEntry;
  readonly limit?: number;
}

export class VoiceMemoryApiError extends Error {
  readonly status: number;
  readonly code: VoiceMemoryErrorCode;
  readonly entries?: readonly VoiceMemoryEntry[];
  readonly existingEntry?: VoiceMemoryEntry;
  readonly currentEntry?: VoiceMemoryEntry;
  readonly limit?: number;

  constructor(options: VoiceMemoryApiErrorOptions) {
    super(options.message);
    this.name = 'VoiceMemoryApiError';
    this.status = options.status;
    this.code = options.code;
    if (options.entries) this.entries = options.entries;
    if (options.existingEntry) this.existingEntry = options.existingEntry;
    if (options.currentEntry) this.currentEntry = options.currentEntry;
    if (options.limit !== undefined) this.limit = options.limit;
  }
}

export function isVoiceMemoryApiError(err: unknown): err is VoiceMemoryApiError {
  return err instanceof VoiceMemoryApiError;
}

interface RawErrorPayload {
  error?: {
    code?: unknown;
    message?: unknown;
  };
  entries?: unknown;
  existing_entry?: unknown;
  current_entry?: unknown;
  limit?: unknown;
}

function classifyErrorCode(status: number, rawCode: unknown): VoiceMemoryErrorCode {
  if (typeof rawCode === 'string' && KNOWN_ERROR_CODES.has(rawCode)) {
    return rawCode as VoiceMemoryErrorCode;
  }
  if (status === 404) return 'not_found';
  if (status === 422) return 'invalid_memory_entry';
  if (status === 503) return 'memory_unavailable';
  if (status === 400) return 'invalid_request';
  return 'unknown';
}

async function parseErrorResponse(
  res: Response,
  fallbackMessage: string
): Promise<VoiceMemoryApiError> {
  let payload: RawErrorPayload | null = null;
  try {
    const parsed: unknown = await res.json();
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      payload = parsed;
    }
  } catch {
    payload = null;
  }

  const code = classifyErrorCode(res.status, payload?.error?.code);
  const message =
    typeof payload?.error?.message === 'string' && payload.error.message.trim().length > 0
      ? payload.error.message
      : fallbackMessage;

  const entries = Array.isArray(payload?.entries)
    ? (payload.entries as VoiceMemoryEntry[])
    : undefined;
  const existingEntry =
    payload?.existing_entry && typeof payload.existing_entry === 'object'
      ? (payload.existing_entry as VoiceMemoryEntry)
      : undefined;
  const currentEntry =
    payload?.current_entry && typeof payload.current_entry === 'object'
      ? (payload.current_entry as VoiceMemoryEntry)
      : undefined;
  const limit = typeof payload?.limit === 'number' ? payload.limit : undefined;

  return new VoiceMemoryApiError({
    status: res.status,
    code,
    message,
    ...(entries ? { entries } : {}),
    ...(existingEntry ? { existingEntry } : {}),
    ...(currentEntry ? { currentEntry } : {}),
    ...(limit !== undefined ? { limit } : {}),
  });
}

const JSON_HEADERS = { 'Content-Type': 'application/json' } as const;

/** GET /api/v1/voice/memory */
export async function listVoiceMemory(): Promise<VoiceMemoryListResponse> {
  const res = await apiFetch('/api/v1/voice/memory', {
    suppressAccessDeniedToast: true,
  });
  if (!res.ok) {
    throw await parseErrorResponse(res, "Couldn't load saved memory right now.");
  }
  const data = (await res.json()) as VoiceMemoryListResponse;
  return {
    ...data,
    entries: Array.isArray(data.entries) ? data.entries : [],
  };
}

/**
 * POST /api/v1/voice/memory
 *
 * Always sends `Content-Type: application/json`, never sends `source_kind`
 * (strictly server-derived), sends explicit `scope: "global" | "project"`,
 * and includes `project_id` iff `scope === "project"`.
 */
export async function createVoiceMemory(
  input: CreateVoiceMemoryInput
): Promise<VoiceMemoryMutationResponse> {
  const body: Record<string, unknown> = {
    kind: input.kind,
    key: input.key,
    value: input.value,
    display_text: input.display_text,
    scope: input.scope,
  };
  if (input.scope === 'project' && input.project_id) {
    body.project_id = input.project_id;
  }
  if (input.scope === 'project' && input.ref_kind && input.ref_kind !== 'none') {
    body.ref_kind = input.ref_kind;
    if (input.ref_id) body.ref_id = input.ref_id;
  }
  if (input.pinned !== undefined) {
    body.pinned = input.pinned;
  }
  if (input.expires_at !== undefined && input.expires_at !== '') {
    body.expires_at = input.expires_at;
  }
  if (input.proposal_id) {
    body.proposal_id = input.proposal_id;
    if (input.proposal_memory_version !== undefined) {
      body.proposal_memory_version = input.proposal_memory_version;
    }
  }
  if (input.replace_entry_id) {
    body.replace_entry_id = input.replace_entry_id;
    if (input.replace_revision !== undefined) {
      body.replace_revision = input.replace_revision;
    }
  }

  const res = await apiFetch('/api/v1/voice/memory', {
    method: 'POST',
    headers: JSON_HEADERS,
    body: JSON.stringify(body),
    suppressAccessDeniedToast: true,
  });
  if (!res.ok) {
    throw await parseErrorResponse(res, 'Unable to save memory right now.');
  }
  return (await res.json()) as VoiceMemoryMutationResponse;
}

/**
 * PATCH /api/v1/voice/memory/{id}
 *
 * Always sends `Content-Type: application/json` and `expected_revision`, never
 * sends `source_kind`, and omits `project_id` when `scope === "global"`.
 */
export async function updateVoiceMemory(
  id: string,
  input: UpdateVoiceMemoryInput
): Promise<VoiceMemoryMutationResponse> {
  const body: Record<string, unknown> = {
    expected_revision: input.expected_revision,
  };
  if (input.key !== undefined) body.key = input.key;
  if (input.value !== undefined) body.value = input.value;
  if (input.display_text !== undefined) body.display_text = input.display_text;
  if (input.scope !== undefined) {
    body.scope = input.scope;
    if (input.scope === 'project' && input.project_id) {
      body.project_id = input.project_id;
    }
  }
  if (input.scope !== 'global' && input.ref_kind !== undefined) {
    body.ref_kind = input.ref_kind;
    if (input.ref_kind !== 'none' && input.ref_id) {
      body.ref_id = input.ref_id;
    }
  }
  if (input.pinned !== undefined) body.pinned = input.pinned;
  if (input.clear_expires_at) {
    body.clear_expires_at = true;
  } else if (input.expires_at !== undefined) {
    body.expires_at = input.expires_at;
  }

  const res = await apiFetch(`/api/v1/voice/memory/${encodeURIComponent(id)}`, {
    method: 'PATCH',
    headers: JSON_HEADERS,
    body: JSON.stringify(body),
    suppressAccessDeniedToast: true,
  });
  if (!res.ok) {
    throw await parseErrorResponse(res, 'Unable to update memory right now.');
  }
  return (await res.json()) as VoiceMemoryMutationResponse;
}

/** DELETE /api/v1/voice/memory/{id} */
export async function deleteVoiceMemory(id: string): Promise<VoiceMemoryDeleteResponse> {
  const res = await apiFetch(`/api/v1/voice/memory/${encodeURIComponent(id)}`, {
    method: 'DELETE',
    suppressAccessDeniedToast: true,
  });
  if (!res.ok) {
    throw await parseErrorResponse(res, 'Unable to forget memory right now.');
  }
  return (await res.json()) as VoiceMemoryDeleteResponse;
}

/** POST /api/v1/voice/memory/clear */
export async function clearVoiceMemory(): Promise<VoiceMemoryClearResponse> {
  const res = await apiFetch('/api/v1/voice/memory/clear', {
    method: 'POST',
    headers: JSON_HEADERS,
    body: JSON.stringify({ confirm: true }),
    suppressAccessDeniedToast: true,
  });
  if (!res.ok) {
    throw await parseErrorResponse(res, 'Unable to clear memory right now.');
  }
  return (await res.json()) as VoiceMemoryClearResponse;
}

/** PUT /api/v1/voice/memory/pause */
export async function setVoiceMemoryPaused(paused: boolean): Promise<VoiceMemoryPauseResponse> {
  const res = await apiFetch('/api/v1/voice/memory/pause', {
    method: 'PUT',
    headers: JSON_HEADERS,
    body: JSON.stringify({ paused }),
    suppressAccessDeniedToast: true,
  });
  if (!res.ok) {
    throw await parseErrorResponse(res, 'Unable to update memory pause state right now.');
  }
  return (await res.json()) as VoiceMemoryPauseResponse;
}
