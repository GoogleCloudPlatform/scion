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

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import type { AtifWorkerRequest, AtifWorkerResponse } from './atif-parse-worker.js';
import {
  MAX_ATIF_DECOMPRESSED_BYTES,
  MAX_ATIF_JSON_DEPTH,
  MAX_ATIF_JSON_NODES,
  MAX_ATIF_STEPS,
} from './atif-parse-core.js';

type WorkerGlobal = {
  onmessage: ((event: MessageEvent<AtifWorkerRequest>) => Promise<void>) | null;
  postMessage: (message: AtifWorkerResponse) => void;
};

describe('atif-parse-worker wire protocol', () => {
  let posted: AtifWorkerResponse[];
  let prevOnMessage: WorkerGlobal['onmessage'];
  let prevPostMessage: WorkerGlobal['postMessage'];

  beforeEach(async () => {
    posted = [];
    const g = globalThis as unknown as WorkerGlobal;
    prevOnMessage = g.onmessage;
    prevPostMessage = g.postMessage;
    g.postMessage = (msg: AtifWorkerResponse): void => {
      posted.push(msg);
    };
    vi.resetModules();
    await import('./atif-parse-worker.js');
  });

  afterEach(() => {
    const g = globalThis as unknown as WorkerGlobal;
    g.onmessage = prevOnMessage;
    g.postMessage = prevPostMessage;
  });

  async function sendToWorker(
    json: string,
    overrides: Partial<Omit<AtifWorkerRequest, 'buffer'>> = {}
  ): Promise<AtifWorkerResponse> {
    const bytes = new TextEncoder().encode(json);
    const req: AtifWorkerRequest = {
      buffer: bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength),
      contentEncoding: 'identity',
      maxDecompressedBytes: MAX_ATIF_DECOMPRESSED_BYTES,
      maxSteps: MAX_ATIF_STEPS,
      maxNodes: MAX_ATIF_JSON_NODES,
      maxDepth: MAX_ATIF_JSON_DEPTH,
      ...overrides,
    };
    const g = globalThis as unknown as WorkerGlobal;
    await g.onmessage?.({ data: req } as MessageEvent<AtifWorkerRequest>);
    expect(posted).toHaveLength(1);
    return posted[0];
  }

  it('posts ok:true with parsed trajectory for valid payloads', async () => {
    const res = await sendToWorker(
      JSON.stringify({ schema_version: 'ATIF-v1.8', steps: [{ step_id: 1 }] })
    );
    expect(res.ok).toBe(true);
    if (res.ok) {
      expect(res.trajectory.steps).toHaveLength(1);
    }
  });

  it('maps AtifTooLargeError(node_count) to ok:false with tooLargeReason', async () => {
    const extra = Array.from({ length: 50 }, (_, i) => ({ idx: i }));
    const res = await sendToWorker(JSON.stringify({ steps: [{ step_id: 1, extra }] }), {
      maxNodes: 20,
    });
    expect(res).toMatchObject({
      ok: false,
      tooLargeReason: 'node_count',
    });
    if (!res.ok) {
      expect(res.message).toMatch(/20 JSON nodes/);
    }
  });

  it('maps AtifTooLargeError(nesting_depth) to ok:false with tooLargeReason', async () => {
    const deep = `${'{"n":'.repeat(600)}1${'}'.repeat(600)}`;
    const res = await sendToWorker(`{"steps":[{"step_id":1,"extra":${deep}}]}`);
    expect(res).toMatchObject({
      ok: false,
      tooLargeReason: 'nesting_depth',
    });
    if (!res.ok) {
      expect(res.message).toMatch(/nesting depth limit/i);
    }
  });

  it('posts ok:false without tooLargeReason for non-size parse errors', async () => {
    const res = await sendToWorker('{not-json');
    expect(res.ok).toBe(false);
    if (!res.ok) {
      expect(res.tooLargeReason).toBeUndefined();
      expect(res.message).toMatch(/Failed to parse ATIF JSON/);
    }
  });

  it('parses ATIF-v2.0 NDJSON payloads and maps line_size errors in worker', async () => {
    const ndjson = [
      JSON.stringify({
        type: 'meta',
        meta: { schema_version: 'ATIF-v2.0', document_type: 'trajectories' },
      }),
      JSON.stringify({
        type: 'trajectory',
        trajectory_id: 't1',
        trajectory: { agent: { name: 'claude-code' } },
      }),
      JSON.stringify({
        type: 'step',
        trajectory_id: 't1',
        step: { step_id: 1, source: 'user', content: [{ type: 'text', text: 'hello v2' }] },
      }),
    ].join('\n');

    const okRes = await sendToWorker(ndjson);
    expect(okRes.ok).toBe(true);
    if (okRes.ok) {
      expect(okRes.trajectory.schemaVersion).toBe('ATIF-v2.0');
      expect(okRes.trajectory.steps).toHaveLength(1);
    }

    posted = [];
    const tooLong = await sendToWorker(ndjson, { maxLineBytes: 32 });
    expect(tooLong).toMatchObject({
      ok: false,
      tooLargeReason: 'line_size',
    });
  });
});
