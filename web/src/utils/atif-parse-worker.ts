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
 * Web Worker that decompresses (gzip) and parses an ATIF v1.8 JSON or ATIF v2.0
 * NDJSON payload off the main thread so oversized or pathological trajectories
 * cannot freeze the UI and can be terminated on timeout or drawer close.
 */

import type { NormalizedAtifTrajectory } from '../shared/atif-types.js';
import {
  AtifTooLargeError,
  parseAndValidateAtifPayload,
  type AtifTooLargeReason,
} from './atif-parse-core.js';

export type { AtifTooLargeReason };

export interface AtifWorkerRequest {
  buffer: ArrayBuffer;
  contentEncoding?: string | undefined;
  maxDecompressedBytes: number;
  maxLineBytes?: number | undefined;
  maxSteps: number;
  maxNodes: number;
  maxDepth: number;
}

export type AtifWorkerResponse =
  | { ok: true; trajectory: NormalizedAtifTrajectory }
  | { ok: false; message: string; tooLargeReason?: AtifTooLargeReason | undefined };

self.onmessage = async (event: MessageEvent<AtifWorkerRequest>): Promise<void> => {
  const {
    buffer,
    contentEncoding,
    maxDecompressedBytes,
    maxLineBytes,
    maxSteps,
    maxNodes,
    maxDepth,
  } = event.data;
  try {
    const trajectory = await parseAndValidateAtifPayload(new Uint8Array(buffer), {
      contentEncoding,
      maxDecompressedBytes,
      maxLineBytes,
      maxSteps,
      maxNodes,
      maxDepth,
    });
    self.postMessage({
      ok: true,
      trajectory,
    } satisfies AtifWorkerResponse);
  } catch (err) {
    if (err instanceof AtifTooLargeError) {
      self.postMessage({
        ok: false,
        tooLargeReason: err.reason,
        message: err.message,
      } satisfies AtifWorkerResponse);
      return;
    }
    self.postMessage({
      ok: false,
      message: err instanceof Error ? err.message : 'Failed to decode ATIF payload',
    } satisfies AtifWorkerResponse);
  }
};
