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
 * Data fetching, bounded gzip decompression, Web Worker JSON parsing, and safe
 * rendering helpers for the Track 2 ATIF trajectory Audit UI.
 */

import { apiFetch, extractApiError } from '../client/api.js';
import { browserPath } from '../client/navigation.js';
import { formatNumber } from './format-number.js';
import type {
  TrajectoryRunSessionsResponse,
  TrajectoryRunsListResponse,
  TrajectorySessionATIFDownloadResponse,
} from '../shared/types.js';
import type { AtifStep, AtifSubagentTrajectoryRef, AtifTrajectory } from '../shared/atif-types.js';
import type {
  AtifTooLargeReason,
  AtifWorkerRequest,
  AtifWorkerResponse,
} from './atif-parse-worker.js';

/** Default maximum characters rendered before requiring an explicit Expand click. */
export const DEFAULT_MAX_RENDER_CHARS = 2_000;

/** Upper bound on characters rendered even when a block is expanded in-browser. */
export const MAX_EXPANDED_RENDER_CHARS = 200_000;

/** Default number of ATIF steps rendered per page to bound DOM size on 10k+ step runs. */
export const DEFAULT_STEPS_PAGE_SIZE = 50;

/** Maximum compressed HTTP body accepted by the in-browser viewer (16 MiB). */
export const MAX_ATIF_COMPRESSED_BYTES = 16 * 1024 * 1024;

/** Maximum decompressed ATIF JSON size accepted in-browser (32 MiB). */
export const MAX_ATIF_DECOMPRESSED_BYTES = 32 * 1024 * 1024;

/** Maximum ATIF step count accepted by the in-browser viewer. */
export const MAX_ATIF_STEPS = 50_000;

/** Maximum wall-clock milliseconds allowed for Worker gunzip + JSON.parse. */
export const ATIF_PARSE_TIMEOUT_MS = 10_000;

export type TrajectoryApiErrorKind = 'forbidden' | 'not_found' | 'error';

export class TrajectoryApiError extends Error {
  readonly status: number;
  readonly kind: TrajectoryApiErrorKind;

  constructor(message: string, status: number) {
    super(message);
    this.name = 'TrajectoryApiError';
    this.status = status;
    this.kind = status === 403 ? 'forbidden' : status === 404 ? 'not_found' : 'error';
  }
}

export class AtifTooLargeError extends Error {
  readonly reason: AtifTooLargeReason;

  constructor(reason: AtifTooLargeReason, message: string) {
    super(message);
    this.name = 'AtifTooLargeError';
    this.reason = reason;
  }
}

export interface FetchRunsOptions {
  limit?: number;
  cursor?: string;
  signal?: AbortSignal;
}

export interface FetchRunSessionsOptions {
  limit?: number;
  cursor?: string;
  parserVersion?: string;
  inventorySeq?: number;
  signal?: AbortSignal;
}

export interface FetchSessionDownloadOptions {
  parserVersion?: string;
  inventorySeq?: number;
  /**
   * Pass 'view' when requesting a URL for in-browser fetch (requests a
   * same-origin Hub-proxied capability URL so GCS CORS is not required).
   * Omit for direct file downloads.
   */
  mode?: 'view';
  signal?: AbortSignal;
}

export interface DecodeAtifOptions {
  maxDecompressedBytes?: number;
  maxSteps?: number;
  timeoutMs?: number;
  signal?: AbortSignal;
}

export interface FetchAtifOptions extends DecodeAtifOptions {
  maxCompressedBytes?: number;
}

/**
 * Lists trajectory runs and their Track 2 ATIF conversion status for an agent.
 */
export async function fetchTrajectoryRuns(
  agentId: string,
  opts?: FetchRunsOptions
): Promise<TrajectoryRunsListResponse> {
  const params = new URLSearchParams();
  if (opts?.limit && opts.limit > 0) {
    params.set('limit', String(opts.limit));
  }
  if (opts?.cursor) {
    params.set('cursor', opts.cursor);
  }
  const query = params.toString();
  const url = `/api/v1/agents/${encodeURIComponent(agentId)}/trajectory/runs${query ? `?${query}` : ''}`;
  const res = await apiFetch(url, {
    authErrors: 'caller',
    ...(opts?.signal ? { signal: opts.signal } : {}),
  });
  if (!res.ok) {
    const msg = await extractApiError(res, `HTTP ${res.status}`);
    throw new TrajectoryApiError(msg, res.status);
  }
  return (await res.json()) as TrajectoryRunsListResponse;
}

/**
 * Lists converted ATIF sessions for a single run (or returns its non-converted status).
 */
export async function fetchTrajectoryRunSessions(
  agentId: string,
  runId: string,
  opts?: FetchRunSessionsOptions
): Promise<TrajectoryRunSessionsResponse> {
  const params = new URLSearchParams();
  if (opts?.limit && opts.limit > 0) {
    params.set('limit', String(opts.limit));
  }
  if (opts?.cursor) {
    params.set('cursor', opts.cursor);
  }
  if (opts?.parserVersion && opts.inventorySeq !== undefined) {
    params.set('parser_version', opts.parserVersion);
    params.set('inventory_seq', String(opts.inventorySeq));
  }
  const query = params.toString();
  const url = `/api/v1/agents/${encodeURIComponent(agentId)}/trajectory/runs/${encodeURIComponent(runId)}/sessions${query ? `?${query}` : ''}`;
  const res = await apiFetch(url, {
    authErrors: 'caller',
    ...(opts?.signal ? { signal: opts.signal } : {}),
  });
  if (!res.ok) {
    const msg = await extractApiError(res, `HTTP ${res.status}`);
    throw new TrajectoryApiError(msg, res.status);
  }
  return (await res.json()) as TrajectoryRunSessionsResponse;
}

/**
 * Requests an audit-logged short-lived signed GET URL for one session's ATIF artifact.
 */
export async function fetchTrajectorySessionDownload(
  agentId: string,
  runId: string,
  sessionId: string,
  opts?: FetchSessionDownloadOptions
): Promise<TrajectorySessionATIFDownloadResponse> {
  const params = new URLSearchParams();
  if (opts?.parserVersion && opts.inventorySeq !== undefined) {
    params.set('parser_version', opts.parserVersion);
    params.set('inventory_seq', String(opts.inventorySeq));
  }
  if (opts?.mode === 'view') {
    params.set('mode', 'view');
  }
  const query = params.toString();
  const url = `/api/v1/agents/${encodeURIComponent(agentId)}/trajectory/runs/${encodeURIComponent(runId)}/sessions/${encodeURIComponent(sessionId)}/download${query ? `?${query}` : ''}`;
  const res = await apiFetch(url, {
    authErrors: 'caller',
    ...(opts?.signal ? { signal: opts.signal } : {}),
  });
  if (!res.ok) {
    const msg = await extractApiError(res, `HTTP ${res.status}`);
    throw new TrajectoryApiError(msg, res.status);
  }
  return (await res.json()) as TrajectorySessionATIFDownloadResponse;
}

/**
 * Validates that a signed download URL returned by the Hub uses an allowed
 * scheme (http:, https:, or same-origin root-relative path).
 */
export function isSafeDownloadUrl(rawUrl: string): boolean {
  const trimmed = rawUrl.trim();
  if (!trimmed) return false;
  if (trimmed.startsWith('/') && !trimmed.startsWith('//')) {
    return true;
  }
  try {
    const parsed = new URL(trimmed);
    return parsed.protocol === 'https:' || parsed.protocol === 'http:';
  } catch {
    return false;
  }
}

/** Returns true if bytes begin with the RFC 1952 gzip magic header (0x1f 0x8b). */
export function isGzipBytes(bytes: Uint8Array): boolean {
  return bytes.length >= 2 && bytes[0] === 0x1f && bytes[1] === 0x8b;
}

/**
 * Streams an HTTP response body up to maxBytes, aborting/cancelling the reader
 * immediately if the payload exceeds the cap.
 */
export async function readBoundedResponseBytes(
  res: Response,
  maxBytes = MAX_ATIF_COMPRESSED_BYTES
): Promise<Uint8Array> {
  const contentLengthHeader = res.headers?.get('content-length');
  if (contentLengthHeader) {
    const declared = Number.parseInt(contentLengthHeader, 10);
    if (Number.isFinite(declared) && declared > maxBytes) {
      try {
        await res.body?.cancel();
      } catch {
        // ignore cancel errors
      }
      throw new AtifTooLargeError(
        'compressed_size',
        `ATIF artifact size (${formatNumber(declared)} bytes) exceeds browser viewer limit (${formatNumber(maxBytes)} bytes)`
      );
    }
  }

  if (!res.body) {
    const buf = await res.arrayBuffer();
    if (buf.byteLength > maxBytes) {
      throw new AtifTooLargeError(
        'compressed_size',
        `ATIF artifact exceeds browser viewer limit (${formatNumber(maxBytes)} bytes)`
      );
    }
    return new Uint8Array(buf);
  }

  const reader = res.body.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;

  try {
    for (;;) {
      const result: ReadableStreamReadResult<unknown> = await reader.read();
      if (result.done) break;
      if (!(result.value instanceof Uint8Array) || result.value.byteLength === 0) continue;
      total += result.value.byteLength;
      if (total > maxBytes) {
        await reader.cancel();
        throw new AtifTooLargeError(
          'compressed_size',
          `ATIF artifact exceeds browser viewer limit (${formatNumber(maxBytes)} bytes)`
        );
      }
      chunks.push(result.value);
    }
  } finally {
    reader.releaseLock();
  }

  const out = new Uint8Array(total);
  let offset = 0;
  for (const chunk of chunks) {
    out.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return out;
}

/**
 * Decompresses a gzip byte buffer using the Web Streams DecompressionStream API
 * with an upper bound on decompressed output size to guard against gzip bombs.
 */
export async function gunzipBytes(
  bytes: Uint8Array,
  maxBytes = MAX_ATIF_DECOMPRESSED_BYTES
): Promise<Uint8Array> {
  if (typeof DecompressionStream === 'undefined') {
    throw new Error('This browser does not support gzip decompression (DecompressionStream)');
  }
  const stream = new ReadableStream<Uint8Array>({
    start(controller): void {
      controller.enqueue(bytes);
      controller.close();
    },
  });
  const decompressedStream = stream.pipeThrough(new DecompressionStream('gzip'));
  const reader = decompressedStream.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;

  try {
    for (;;) {
      const result: ReadableStreamReadResult<unknown> = await reader.read();
      if (result.done) break;
      if (!(result.value instanceof Uint8Array) || result.value.byteLength === 0) continue;
      total += result.value.byteLength;
      if (total > maxBytes) {
        await reader.cancel();
        throw new AtifTooLargeError(
          'decompressed_size',
          `Decompressed ATIF trajectory exceeds browser viewer limit (${formatNumber(maxBytes)} bytes)`
        );
      }
      chunks.push(result.value);
    }
  } finally {
    reader.releaseLock();
  }

  const out = new Uint8Array(total);
  let offset = 0;
  for (const chunk of chunks) {
    out.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return out;
}

function decodeAtifInWorker(
  rawBytes: Uint8Array,
  contentEncoding: string | undefined,
  maxDecompressedBytes: number,
  maxSteps: number,
  timeoutMs: number,
  signal?: AbortSignal
): Promise<AtifTrajectory> {
  return new Promise<AtifTrajectory>((resolve, reject) => {
    if (signal?.aborted) {
      reject(new DOMException('The operation was aborted.', 'AbortError'));
      return;
    }

    let worker: Worker;
    try {
      const workerPath = import.meta.env.DEV
        ? '/src/utils/atif-parse-worker.ts'
        : '/assets/atif-parse-worker.js';
      worker = new Worker(browserPath(workerPath), {
        type: 'module',
      });
    } catch (err) {
      reject(err instanceof Error ? err : new Error('Failed to start ATIF parse worker'));
      return;
    }

    let settled = false;
    const cleanup = (): void => {
      clearTimeout(timer);
      if (signal) {
        signal.removeEventListener('abort', onAbort);
      }
      worker.terminate();
    };

    const onAbort = (): void => {
      if (settled) return;
      settled = true;
      cleanup();
      reject(new DOMException('The operation was aborted.', 'AbortError'));
    };

    const timer = setTimeout(() => {
      if (settled) return;
      settled = true;
      cleanup();
      reject(
        new AtifTooLargeError(
          'parse_timeout',
          `ATIF trajectory parsing exceeded the ${Math.round(timeoutMs / 1000)}s browser limit`
        )
      );
    }, timeoutMs);

    if (signal) {
      signal.addEventListener('abort', onAbort, { once: true });
    }

    worker.onmessage = (event: MessageEvent<AtifWorkerResponse>): void => {
      if (settled) return;
      settled = true;
      cleanup();
      const data = event.data;
      if (data && data.ok) {
        resolve(data.trajectory);
        return;
      }
      if (data && data.tooLargeReason) {
        reject(new AtifTooLargeError(data.tooLargeReason, data.message));
        return;
      }
      reject(new Error(data?.message || 'Failed to decode ATIF trajectory'));
    };

    worker.onerror = (event: ErrorEvent): void => {
      if (settled) return;
      settled = true;
      cleanup();
      reject(new Error(event.message || 'ATIF parse worker failed'));
    };

    // Copy into a standalone ArrayBuffer so transferring it never detaches a caller's view.
    const transferable = new Uint8Array(rawBytes.byteLength);
    transferable.set(rawBytes);
    const req: AtifWorkerRequest = {
      buffer: transferable.buffer,
      contentEncoding,
      maxDecompressedBytes,
      maxSteps,
    };
    worker.postMessage(req, [transferable.buffer]);
  });
}

async function decodeAtifInProcess(
  rawBytes: Uint8Array,
  contentEncoding: string | undefined,
  maxDecompressedBytes: number,
  maxSteps: number
): Promise<AtifTrajectory> {
  const encoding = (contentEncoding ?? '').trim().toLowerCase();
  const shouldGunzip = isGzipBytes(rawBytes);

  let jsonBytes: Uint8Array;
  if (shouldGunzip) {
    jsonBytes = await gunzipBytes(rawBytes, maxDecompressedBytes);
  } else if (encoding === 'gzip' && rawBytes.byteLength === 0) {
    throw new Error('ATIF payload is empty');
  } else {
    if (rawBytes.byteLength > maxDecompressedBytes) {
      throw new AtifTooLargeError(
        'decompressed_size',
        `ATIF trajectory exceeds browser viewer limit (${formatNumber(maxDecompressedBytes)} bytes)`
      );
    }
    jsonBytes = rawBytes;
  }

  const text = new TextDecoder('utf-8', { fatal: false }).decode(jsonBytes);
  let parsed: unknown;
  try {
    parsed = JSON.parse(text);
  } catch (err) {
    const detail = err instanceof Error ? err.message : 'invalid JSON';
    throw new Error(`Failed to parse ATIF JSON: ${detail}`, { cause: err });
  }

  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
    throw new Error('ATIF payload must be a JSON object');
  }
  const obj = parsed as Record<string, unknown>;
  if (!Array.isArray(obj.steps)) {
    throw new Error('ATIF payload is missing a steps array');
  }
  if (obj.steps.length > maxSteps) {
    throw new AtifTooLargeError(
      'step_count',
      `ATIF trajectory has ${formatNumber(obj.steps.length)} steps, exceeding the browser viewer limit of ${formatNumber(maxSteps)} steps`
    );
  }
  return obj as AtifTrajectory;
}

/**
 * Decodes an ATIF payload buffer according to content_encoding and gzip magic
 * bytes, then parses and validates the resulting JSON object.
 *
 * Uses a Web Worker with a hard timeout when Worker is available (real
 * browsers) so decompression and JSON.parse never block the main thread.
 */
export async function decodeAtifPayload(
  buffer: ArrayBuffer | Uint8Array,
  contentEncoding?: string,
  maxBytesOrOpts: number | DecodeAtifOptions = MAX_ATIF_DECOMPRESSED_BYTES
): Promise<AtifTrajectory> {
  const rawBytes = buffer instanceof Uint8Array ? buffer : new Uint8Array(buffer);
  const opts: DecodeAtifOptions =
    typeof maxBytesOrOpts === 'number' ? { maxDecompressedBytes: maxBytesOrOpts } : maxBytesOrOpts;

  const maxDecompressedBytes = opts.maxDecompressedBytes ?? MAX_ATIF_DECOMPRESSED_BYTES;
  const maxSteps = opts.maxSteps ?? MAX_ATIF_STEPS;
  const timeoutMs = opts.timeoutMs ?? ATIF_PARSE_TIMEOUT_MS;

  if (typeof Worker !== 'undefined') {
    return decodeAtifInWorker(
      rawBytes,
      contentEncoding,
      maxDecompressedBytes,
      maxSteps,
      timeoutMs,
      opts.signal
    );
  }

  return decodeAtifInProcess(rawBytes, contentEncoding, maxDecompressedBytes, maxSteps);
}

/**
 * Fetches an ATIF trajectory directly from a Hub-issued capability URL without
 * attaching Hub credentials, streams the compressed body under a byte bound,
 * decompresses gzip if needed, and parses JSON.
 */
export async function fetchAndDecodeAtifFromSignedUrl(
  download: TrajectorySessionATIFDownloadResponse,
  signalOrOpts?: AbortSignal | FetchAtifOptions
): Promise<AtifTrajectory> {
  if (!download.url || !isSafeDownloadUrl(download.url)) {
    throw new Error('Download response did not include a valid signed URL');
  }
  const opts: FetchAtifOptions =
    signalOrOpts && 'aborted' in signalOrOpts ? { signal: signalOrOpts } : (signalOrOpts ?? {});
  const maxCompressedBytes = opts.maxCompressedBytes ?? MAX_ATIF_COMPRESSED_BYTES;

  // Capability URLs are self-authenticating and must not carry Hub session
  // cookies or Authorization headers.
  // eslint-disable-next-line no-restricted-globals -- signed storage/capability URL must omit Hub credentials
  const res = await fetch(download.url, {
    method: 'GET',
    credentials: 'omit',
    ...(opts.signal ? { signal: opts.signal } : {}),
  });
  if (!res.ok) {
    throw new TrajectoryApiError(`Failed to fetch ATIF content (HTTP ${res.status})`, res.status);
  }
  const bytes = await readBoundedResponseBytes(res, maxCompressedBytes);
  return decodeAtifPayload(bytes, download.content_encoding, opts);
}

/**
 * Builds a safe client-side download filename for a session's ATIF artifact.
 */
export function buildAtifDownloadFilename(
  sessionId: string,
  download: Pick<TrajectorySessionATIFDownloadResponse, 'content_encoding' | 'file_format'>
): string {
  const safeId = sessionId.replace(/[^a-zA-Z0-9._-]+/g, '_').replace(/^_+|_+$/g, '') || 'session';
  const encoding = (download.content_encoding ?? '').trim().toLowerCase();
  const ext = encoding === 'gzip' ? '.atif.json.gz' : '.atif.json';
  return `${safeId}${ext}`;
}

/**
 * Extracts keys from an object that are not in the known schema key set.
 * Returns null when there are no unknown keys.
 */
export function extractUnknownFields(
  obj: Record<string, unknown> | null | undefined,
  knownKeys: ReadonlySet<string>
): Record<string, unknown> | null {
  if (!obj || typeof obj !== 'object' || Array.isArray(obj)) return null;
  let result: Record<string, unknown> | null = null;
  for (const key of Object.keys(obj)) {
    if (!knownKeys.has(key)) {
      if (!result) result = {};
      result[key] = obj[key];
    }
  }
  return result;
}

export interface TruncatedTextResult {
  text: string;
  truncated: boolean;
  totalChars: number;
}

/**
 * Truncates untrusted text to at most maxChars characters for initial display.
 */
export function truncateText(
  value: string,
  maxChars = DEFAULT_MAX_RENDER_CHARS
): TruncatedTextResult {
  const totalChars = value.length;
  if (totalChars <= maxChars) {
    return { text: value, truncated: false, totalChars };
  }
  return {
    text: `${value.slice(0, maxChars)}…`,
    truncated: true,
    totalChars,
  };
}

/**
 * Safely stringifies an arbitrary JSON value for plain-text rendering with
 * optional character truncation.
 */
export function safeJsonPretty(
  value: unknown,
  maxChars = DEFAULT_MAX_RENDER_CHARS
): TruncatedTextResult {
  let formatted: string;
  try {
    formatted = JSON.stringify(value, null, 2) ?? String(value);
  } catch {
    formatted = String(value);
  }
  return truncateText(formatted, maxChars);
}

/**
 * Formats an ATIF USD cost figure concisely, or returns null when absent.
 */
export function formatAtifCost(costUsd?: number | null): string | null {
  if (costUsd === null || costUsd === undefined || !Number.isFinite(costUsd)) {
    return null;
  }
  if (costUsd === 0) return '$0.00';
  if (Math.abs(costUsd) < 0.01) {
    return `$${costUsd.toFixed(4)}`;
  }
  return `$${costUsd.toFixed(2)}`;
}

/**
 * Resolves an embedded subagent reference strictly via trajectory_id per
 * ATIF-v1.8 schema rules (session_id is informational only and never a key).
 */
export function resolveEmbeddedSubagent(
  root: AtifTrajectory,
  ref: AtifSubagentTrajectoryRef
): AtifTrajectory | null {
  if (!ref.trajectory_id || !Array.isArray(root.subagent_trajectories)) {
    return null;
  }
  return (
    root.subagent_trajectories.find(
      (sub) =>
        sub && typeof sub.trajectory_id === 'string' && sub.trajectory_id === ref.trajectory_id
    ) ?? null
  );
}

/**
 * Filters ATIF steps by source ('all' | 'user' | 'agent' | 'system').
 */
export function filterAtifSteps(steps: readonly AtifStep[], sourceFilter: string): AtifStep[] {
  if (!sourceFilter || sourceFilter === 'all') {
    return [...steps];
  }
  return steps.filter((step) => step && step.source === sourceFilter);
}

export interface PaginatedStepsResult {
  items: AtifStep[];
  page: number;
  totalPages: number;
  totalItems: number;
  startIndex: number;
  endIndex: number;
}

/**
 * Returns a bounded slice of steps for the given 1-based page number.
 */
export function paginateAtifSteps(
  steps: readonly AtifStep[],
  requestedPage: number,
  pageSize = DEFAULT_STEPS_PAGE_SIZE
): PaginatedStepsResult {
  const safePageSize = Math.max(1, Math.floor(pageSize));
  const totalItems = steps.length;
  const totalPages = Math.max(1, Math.ceil(totalItems / safePageSize));
  const page = Math.min(Math.max(1, Math.floor(requestedPage)), totalPages);
  const startIndex = (page - 1) * safePageSize;
  const endIndex = Math.min(startIndex + safePageSize, totalItems);
  return {
    items: steps.slice(startIndex, endIndex),
    page,
    totalPages,
    totalItems,
    startIndex,
    endIndex,
  };
}
