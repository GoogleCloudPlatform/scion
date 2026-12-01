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
 * Web Worker that decompresses (gzip) and parses an ATIF JSON payload off the
 * main thread so oversized or pathological trajectories cannot freeze the UI
 * and can be terminated on timeout or drawer close.
 */

import type { AtifTrajectory } from '../shared/atif-types.js';

export type AtifTooLargeReason =
  | 'compressed_size'
  | 'decompressed_size'
  | 'step_count'
  | 'parse_timeout';

export interface AtifWorkerRequest {
  buffer: ArrayBuffer;
  contentEncoding?: string | undefined;
  maxDecompressedBytes: number;
  maxSteps: number;
}

export type AtifWorkerResponse =
  | { ok: true; trajectory: AtifTrajectory }
  | { ok: false; message: string; tooLargeReason?: AtifTooLargeReason | undefined };

function isGzipBytes(bytes: Uint8Array): boolean {
  return bytes.length >= 2 && bytes[0] === 0x1f && bytes[1] === 0x8b;
}

async function gunzipBounded(bytes: Uint8Array, maxBytes: number): Promise<Uint8Array> {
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
        const err = new Error(
          `Decompressed ATIF trajectory exceeds browser viewer limit (${maxBytes} bytes)`
        ) as Error & { tooLargeReason?: AtifTooLargeReason };
        err.tooLargeReason = 'decompressed_size';
        throw err;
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

self.onmessage = async (event: MessageEvent<AtifWorkerRequest>): Promise<void> => {
  const { buffer, contentEncoding, maxDecompressedBytes, maxSteps } = event.data;
  try {
    const rawBytes = new Uint8Array(buffer);
    const encoding = (contentEncoding ?? '').trim().toLowerCase();
    let jsonBytes: Uint8Array;

    if (isGzipBytes(rawBytes)) {
      jsonBytes = await gunzipBounded(rawBytes, maxDecompressedBytes);
    } else if (encoding === 'gzip' && rawBytes.byteLength === 0) {
      throw new Error('ATIF payload is empty');
    } else {
      if (rawBytes.byteLength > maxDecompressedBytes) {
        self.postMessage({
          ok: false,
          tooLargeReason: 'decompressed_size',
          message: `ATIF trajectory exceeds browser viewer limit (${maxDecompressedBytes} bytes)`,
        } satisfies AtifWorkerResponse);
        return;
      }
      jsonBytes = rawBytes;
    }

    const text = new TextDecoder('utf-8', { fatal: false }).decode(jsonBytes);
    let parsed: unknown;
    try {
      parsed = JSON.parse(text);
    } catch (err) {
      const detail = err instanceof Error ? err.message : 'invalid JSON';
      self.postMessage({
        ok: false,
        message: `Failed to parse ATIF JSON: ${detail}`,
      } satisfies AtifWorkerResponse);
      return;
    }

    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
      self.postMessage({
        ok: false,
        message: 'ATIF payload must be a JSON object',
      } satisfies AtifWorkerResponse);
      return;
    }
    const obj = parsed as Record<string, unknown>;
    if (!Array.isArray(obj.steps)) {
      self.postMessage({
        ok: false,
        message: 'ATIF payload is missing a steps array',
      } satisfies AtifWorkerResponse);
      return;
    }
    if (obj.steps.length > maxSteps) {
      self.postMessage({
        ok: false,
        tooLargeReason: 'step_count',
        message: `ATIF trajectory has ${obj.steps.length} steps, exceeding the browser viewer limit of ${maxSteps} steps`,
      } satisfies AtifWorkerResponse);
      return;
    }

    self.postMessage({
      ok: true,
      trajectory: obj as AtifTrajectory,
    } satisfies AtifWorkerResponse);
  } catch (err) {
    const typed = err as Error & { tooLargeReason?: AtifTooLargeReason };
    self.postMessage({
      ok: false,
      tooLargeReason: typed.tooLargeReason,
      message: typed instanceof Error ? typed.message : 'Failed to decode ATIF payload',
    } satisfies AtifWorkerResponse);
  }
};
