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
 * Worker-safe, DOM-free ATIF payload decompression, JSON parsing, and
 * structural/resource-bound validation shared by both the Web Worker
 * (`atif-parse-worker.ts`) and the in-process fallback (`trajectory-atif.ts`).
 */

import type { AtifTrajectory } from '../shared/atif-types.js';

/** Maximum decompressed ATIF JSON size accepted in-browser (32 MiB). */
export const MAX_ATIF_DECOMPRESSED_BYTES = 32 * 1024 * 1024;

/** Maximum ATIF step count accepted by the in-browser viewer. */
export const MAX_ATIF_STEPS = 50_000;

/**
 * Maximum total JSON value nodes (objects, arrays, and primitives) accepted in
 * a parsed ATIF payload. Guards against small gzipped payloads whose nested
 * `extra` trees contain millions of nodes and would stall the main thread on
 * structured clone or rendering.
 */
export const MAX_ATIF_JSON_NODES = 1_500_000;

/**
 * Maximum JSON container nesting depth (nested objects/arrays) accepted in a
 * parsed ATIF payload. Guards against small deeply nested payloads that pass
 * `MAX_ATIF_JSON_NODES` but overflow V8's recursive structured clone
 * (`postMessage`) or `JSON.stringify` call stack (~2,000 levels in Chromium).
 */
export const MAX_ATIF_JSON_DEPTH = 512;

export type AtifTooLargeReason =
  | 'compressed_size'
  | 'decompressed_size'
  | 'step_count'
  | 'node_count'
  | 'nesting_depth'
  | 'parse_timeout';

export class AtifTooLargeError extends Error {
  readonly reason: AtifTooLargeReason;

  constructor(reason: AtifTooLargeReason, message: string) {
    super(message);
    this.name = 'AtifTooLargeError';
    this.reason = reason;
  }
}

export interface ParseAtifPayloadOptions {
  contentEncoding?: string | undefined;
  maxDecompressedBytes?: number | undefined;
  maxSteps?: number | undefined;
  maxNodes?: number | undefined;
  maxDepth?: number | undefined;
}

const intFormatter = new Intl.NumberFormat('en-US');

function formatCount(value: number): string {
  return intFormatter.format(value);
}

/** Returns true if bytes begin with the RFC 1952 gzip magic header (0x1f 0x8b). */
export function isGzipBytes(bytes: Uint8Array): boolean {
  return bytes.length >= 2 && bytes[0] === 0x1f && bytes[1] === 0x8b;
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
          `Decompressed ATIF trajectory exceeds browser viewer limit (${formatCount(maxBytes)} bytes)`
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
 * Iteratively counts all JSON value nodes (objects, arrays, and primitives) in
 * `root`, throwing `AtifTooLargeError('node_count', ...)` as soon as the total
 * exceeds `maxNodes`, or `AtifTooLargeError('nesting_depth', ...)` as soon as
 * container nesting depth (nested objects/arrays; primitives = 0, root
 * object/array = 1) exceeds `maxDepth`.
 *
 * Uses an explicit stack so arbitrarily deep nesting cannot overflow the JS
 * call stack.
 */
export function countJsonNodesBounded(
  root: unknown,
  maxNodes = MAX_ATIF_JSON_NODES,
  maxDepth = MAX_ATIF_JSON_DEPTH
): number {
  const rootIsContainer = root !== null && typeof root === 'object';
  const stack: unknown[] = [root];
  const depthStack: number[] = [rootIsContainer ? 1 : 0];
  let count = 0;

  const failNodeCap = (): never => {
    throw new AtifTooLargeError(
      'node_count',
      `ATIF trajectory exceeds the browser viewer limit of ${formatCount(maxNodes)} JSON nodes (deeply nested or overly complex payload)`
    );
  };

  const failDepthCap = (): never => {
    throw new AtifTooLargeError(
      'nesting_depth',
      `ATIF trajectory exceeds the browser viewer nesting depth limit of ${formatCount(maxDepth)} levels`
    );
  };

  while (stack.length > 0) {
    const current = stack.pop();
    const depth = depthStack.pop() ?? 0;
    count++;
    if (count > maxNodes) {
      failNodeCap();
    }
    if (current === null || typeof current !== 'object') {
      continue;
    }
    if (depth > maxDepth) {
      failDepthCap();
    }
    const childDepth = depth + 1;
    if (Array.isArray(current)) {
      const len = current.length;
      if (count + stack.length + len > maxNodes) {
        failNodeCap();
      }
      for (let i = 0; i < len; i++) {
        const child: unknown = current[i];
        if (child !== null && typeof child === 'object') {
          if (childDepth > maxDepth) {
            failDepthCap();
          }
          stack.push(child);
          depthStack.push(childDepth);
        } else {
          count++;
        }
      }
    } else {
      const record = current as Record<string, unknown>;
      for (const key in record) {
        if (!Object.prototype.hasOwnProperty.call(record, key)) continue;
        const child = record[key];
        if (child !== null && typeof child === 'object') {
          if (childDepth > maxDepth) {
            failDepthCap();
          }
          stack.push(child);
          depthStack.push(childDepth);
          if (count + stack.length > maxNodes) {
            failNodeCap();
          }
        } else {
          count++;
          if (count + stack.length > maxNodes) {
            failNodeCap();
          }
        }
      }
    }
  }

  return count;
}

/**
 * Decompresses (when gzipped), UTF-8 decodes, parses, and validates an ATIF
 * JSON payload against byte, step-count, JSON node-count, and nesting-depth
 * caps.
 */
export async function parseAndValidateAtifPayload(
  rawBytes: Uint8Array,
  opts: ParseAtifPayloadOptions = {}
): Promise<AtifTrajectory> {
  const maxDecompressedBytes = opts.maxDecompressedBytes ?? MAX_ATIF_DECOMPRESSED_BYTES;
  const maxSteps = opts.maxSteps ?? MAX_ATIF_STEPS;
  const maxNodes = opts.maxNodes ?? MAX_ATIF_JSON_NODES;
  const maxDepth = opts.maxDepth ?? MAX_ATIF_JSON_DEPTH;
  const encoding = (opts.contentEncoding ?? '').trim().toLowerCase();

  let jsonBytes: Uint8Array;
  if (isGzipBytes(rawBytes)) {
    jsonBytes = await gunzipBytes(rawBytes, maxDecompressedBytes);
  } else if (encoding === 'gzip' && rawBytes.byteLength === 0) {
    throw new Error('ATIF payload is empty');
  } else {
    if (rawBytes.byteLength > maxDecompressedBytes) {
      throw new AtifTooLargeError(
        'decompressed_size',
        `ATIF trajectory exceeds browser viewer limit (${formatCount(maxDecompressedBytes)} bytes)`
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
      `ATIF trajectory has ${formatCount(obj.steps.length)} steps, exceeding the browser viewer limit of ${formatCount(maxSteps)} steps`
    );
  }

  countJsonNodesBounded(obj, maxNodes, maxDepth);

  return obj as AtifTrajectory;
}
