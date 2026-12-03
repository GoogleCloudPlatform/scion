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

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import {
  _setUploadTestConfig,
  DEFAULT_CHUNK_BYTES,
  fitsSingleMultipartRequest,
  formatUploadSize,
  MIN_CHUNK_BYTES,
  UploadCancelledError,
  uploadChatAttachments,
  uploadFileChunked,
  UploadHttpError,
  uploadWorkspaceFiles,
} from './chunked-upload.js';
import { requestUrl } from './__fixtures__/request-url.js';

function json(body: unknown, status = 200, headers: Record<string, string> = {}): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json', ...headers },
  });
}

interface RecordedCall {
  method: string;
  path: string;
  offset: number | null;
  size: number;
  contentType: string | null;
}

interface FakeHubOptions {
  chunkBytes: number;
  maxBytes?: number;
  /** Initial expiresAt offset from clock now (ms). Default 1 h. */
  expiresInMs?: number;
  /** Optional proxy limit: any single or chunk request > proxyLimitBytes returns 413. */
  proxyLimitBytes?: number;
  /** Fail specific chunk call number (1-indexed). */
  failChunkCalls?: Record<
    number,
    | { kind: 'network' }
    | {
        kind: 'status';
        status: number;
        code?: string;
        message?: string;
        details?: Record<string, unknown>;
      }
  >;
  /** Return 202 finalizing on the first N complete calls, then 200. */
  finalizingPolls?: number;
  /** Fail the first N complete calls with 504. */
  failCompleteCalls?: number;
  /** Return 409 upload_busy on the first N complete calls. */
  busyCompleteCalls?: number;
  /** Return 404 on the first N chunk calls (rolling update simulation). */
  rollout404ChunkCalls?: number;
  /** Answer every chunk with received = offset (no progress). */
  noProgress?: boolean;
  /** Return 409 upload_busy on the first N DELETE calls before returning 204. */
  busyDeleteCalls?: number;
  /** Hook called before each chunk response (e.g. to advance a fake clock). */
  onChunk?: (callNumber: number, chunkSize: number) => void;
  /** Hook called before each complete response (e.g. to trigger cancel). */
  onComplete?: (callNumber: number) => void;
  /** Clock provider. */
  now?: () => number;
}

function createFakeHub(opts: FakeHubOptions) {
  const nowFn = opts.now ?? (() => Date.now());
  const calls: RecordedCall[] = [];
  let received = new Uint8Array(0);
  let chunkCallNum = 0;
  let completeCallNum = 0;
  let statusCallNum = 0;
  let deleteCallNum = 0;
  let state: 'uploading' | 'finalizing' | 'completed' | 'aborted' = 'uploading';
  const startBodies: Array<Record<string, unknown>> = [];

  const fetchMock = vi.fn(async (input: string | URL | Request, init?: RequestInit) => {
    const href = requestUrl(input);
    const url = new URL(href, 'http://hub.test');
    const method = (init?.method ?? 'GET').toUpperCase();
    const headers = new Headers(init?.headers);
    const contentType = headers.get('content-type');
    const body = init?.body;
    const size = body instanceof Blob ? body.size : typeof body === 'string' ? body.length : 0;
    const offset = url.searchParams.has('offset') ? Number(url.searchParams.get('offset')) : null;

    calls.push({ method, path: url.pathname, offset, size, contentType });

    // Single-request multipart endpoint (/files)
    if (url.pathname.endsWith('/files') && method === 'POST') {
      if (opts.proxyLimitBytes !== undefined && body instanceof FormData) {
        let total = 0;
        for (const v of body.values()) {
          if (v instanceof Blob) total += v.size;
        }
        if (total > opts.proxyLimitBytes) {
          return new Response('Payload Too Large', { status: 413 });
        }
      }
      return json({ files: [] });
    }

    // Start: POST .../uploads
    if (url.pathname.endsWith('/uploads') && method === 'POST') {
      const parsed = JSON.parse(typeof body === 'string' ? body : '{}') as Record<string, unknown>;
      startBodies.push(parsed);
      received = new Uint8Array(0);
      state = 'uploading';
      const expiresAt = new Date(nowFn() + (opts.expiresInMs ?? 3600_000)).toISOString();
      return json(
        {
          id: 'upl_test123',
          transport: 'hub_chunked',
          chunkBytes: opts.chunkBytes,
          maxBytes: opts.maxBytes ?? 1 << 30,
          received: 0,
          expiresAt,
        },
        201
      );
    }

    // Complete: POST .../uploads/{sid}/complete
    if (url.pathname.endsWith('/complete') && method === 'POST') {
      completeCallNum++;
      opts.onComplete?.(completeCallNum);
      if (init?.signal?.aborted) {
        throw new DOMException('Aborted', 'AbortError');
      }
      if (completeCallNum <= (opts.failCompleteCalls ?? 0)) {
        return json({ error: { code: 'internal_error', message: 'gateway timeout' } }, 504);
      }
      if (completeCallNum <= (opts.busyCompleteCalls ?? 0)) {
        return json({ error: { code: 'upload_busy', message: 'busy' } }, 409);
      }
      if (opts.finalizingPolls && state !== 'completed') {
        state = 'finalizing';
        return json({ state: 'finalizing' }, 202);
      }
      state = 'completed';
      return json({ path: 'file.bin', size: received.length });
    }

    // Abort: DELETE .../uploads/{sid}
    if (method === 'DELETE' && url.pathname.includes('/uploads/')) {
      deleteCallNum++;
      if (deleteCallNum <= (opts.busyDeleteCalls ?? 0)) {
        return json(
          { error: { code: 'upload_busy', message: 'Upload session has an active chunk write' } },
          409
        );
      }
      state = 'aborted';
      return new Response(null, { status: 204 });
    }

    // Status: GET .../uploads/{sid}
    if (method === 'GET' && url.pathname.includes('/uploads/')) {
      statusCallNum++;
      if (state === 'finalizing' && opts.finalizingPolls && statusCallNum >= opts.finalizingPolls) {
        state = 'completed';
      }
      return json({
        id: 'upl_test123',
        state,
        received: received.length,
        declaredSize: received.length,
        expiresAt: new Date(nowFn() + (opts.expiresInMs ?? 3600_000)).toISOString(),
      });
    }

    // Chunk: PUT .../uploads/{sid}?offset=N
    if (method === 'PUT' && url.pathname.includes('/uploads/')) {
      chunkCallNum++;
      opts.onChunk?.(chunkCallNum, size);

      if (opts.rollout404ChunkCalls && chunkCallNum <= opts.rollout404ChunkCalls) {
        return new Response('404 page not found', { status: 404 });
      }

      const injected = opts.failChunkCalls?.[chunkCallNum];
      if (injected) {
        if (injected.kind === 'network') throw new TypeError('Failed to fetch');
        return json(
          {
            error: {
              code: injected.code ?? '',
              message: injected.message ?? `HTTP ${injected.status}`,
              ...(injected.details ? { details: injected.details } : {}),
            },
          },
          injected.status
        );
      }

      if (opts.proxyLimitBytes !== undefined && size > opts.proxyLimitBytes) {
        return new Response('Payload Too Large', { status: 413 });
      }

      if (offset !== received.length) {
        return json(
          {
            error: {
              code: 'offset_mismatch',
              message: `Expected offset ${received.length}, got ${offset}`,
              details: { received: received.length },
            },
          },
          409
        );
      }

      if (opts.noProgress) {
        return json({ received: offset, expiresAt: new Date(nowFn() + 3600_000).toISOString() });
      }

      const bytes = new Uint8Array(await (body as Blob).arrayBuffer());
      const next = new Uint8Array(received.length + bytes.length);
      next.set(received);
      next.set(bytes, received.length);
      received = next;

      return json({
        received: received.length,
        expiresAt: new Date(nowFn() + (opts.expiresInMs ?? 3600_000)).toISOString(),
      });
    }

    return new Response('Not Found', { status: 404 });
  });

  vi.stubGlobal('fetch', fetchMock);
  return {
    calls,
    startBodies,
    received: () => received,
    setReceived: (data: Uint8Array) => {
      received = data;
    },
    getState: () => state,
  };
}

function makeFile(size: number, name = 'test.bin', type = 'application/octet-stream'): File {
  const data = new Uint8Array(size);
  for (let i = 0; i < size; i++) data[i] = (i * 31 + 7) % 251;
  return new File([data], name, { type });
}

describe('chunked-upload', () => {
  beforeEach(() => {
    _setUploadTestConfig({
      retryDelayMs: 0,
      maxBackoffMs: 0,
      abortRetryDelayMs: 0,
      abortMaxBackoffMs: 0,
      minChunkBytes: 4,
    });
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
    _setUploadTestConfig(null);
  });

  it('formats sizes for messages', () => {
    expect(formatUploadSize(1 << 30)).toBe('1 GiB');
    expect(formatUploadSize(8 * 1024 * 1024)).toBe('8 MiB');
    expect(formatUploadSize(1536)).toBe('1.5 KiB');
    expect(formatUploadSize(900)).toBe('900 B');
  });

  it('checks single-request threshold against chunkBytes (§3.2)', () => {
    const fileOf = (size: number) => ({ size }) as Blob;
    expect(
      fitsSingleMultipartRequest([{ path: 'a.txt', file: fileOf(100) }], DEFAULT_CHUNK_BYTES)
    ).toBe(true);
    // Whole body > chunkBytes does not fit.
    expect(
      fitsSingleMultipartRequest(
        [{ path: 'a.bin', file: fileOf(DEFAULT_CHUNK_BYTES) }],
        DEFAULT_CHUNK_BYTES
      )
    ).toBe(false);
    // Two files summing > chunkBytes do not fit.
    expect(
      fitsSingleMultipartRequest(
        [
          { path: 'a.bin', file: fileOf(5 * 1024 * 1024) },
          { path: 'b.bin', file: fileOf(4 * 1024 * 1024) },
        ],
        DEFAULT_CHUNK_BYTES
      )
    ).toBe(false);
  });

  it('uploads a file in chunks (start → PUT chunks → complete) and sends exact bytes', async () => {
    const hub = createFakeHub({ chunkBytes: 10 });
    const file = makeFile(35, 'model.bin');
    const progress: Array<[number, number]> = [];

    const res = await uploadFileChunked('/api/v1/projects/p1/workspace/uploads', file, {
      path: 'dir/model.bin',
      overwrite: true,
      onProgress: (sent, total) => progress.push([sent, total]),
    });

    expect(res.ok).toBe(true);
    expect(hub.startBodies[0]).toEqual({
      name: 'model.bin',
      size: 35,
      mediaType: 'application/octet-stream',
      path: 'dir/model.bin',
      overwrite: true,
    });
    expect(hub.calls.map((c) => [c.method, c.path, c.offset, c.size])).toEqual([
      ['POST', '/api/v1/projects/p1/workspace/uploads', null, expect.any(Number)],
      ['PUT', '/api/v1/projects/p1/workspace/uploads/upl_test123', 0, 10],
      ['PUT', '/api/v1/projects/p1/workspace/uploads/upl_test123', 10, 10],
      ['PUT', '/api/v1/projects/p1/workspace/uploads/upl_test123', 20, 10],
      ['PUT', '/api/v1/projects/p1/workspace/uploads/upl_test123', 30, 5],
      ['POST', '/api/v1/projects/p1/workspace/uploads/upl_test123/complete', null, 2],
    ]);
    expect(
      hub.calls
        .filter((c) => c.method === 'PUT')
        .every((c) => c.contentType === 'application/octet-stream')
    ).toBe(true);
    expect(progress).toEqual([
      [0, 35],
      [10, 35],
      [20, 35],
      [30, 35],
      [35, 35],
    ]);
    expect(Array.from(hub.received())).toEqual(
      Array.from(new Uint8Array(await file.arrayBuffer()))
    );
  });

  it('halves chunk size on 413 and resumes from committed offset (§3.2)', async () => {
    // Server allows 16-byte chunks, proxy caps at 6 bytes → 16 → 8 (413) → 4 (ok).
    const hub = createFakeHub({ chunkBytes: 16, proxyLimitBytes: 6 });
    const file = makeFile(14);

    const res = await uploadFileChunked('/api/v1/projects/p1/workspace/uploads', file);
    expect(res.ok).toBe(true);

    const putSizes = hub.calls.filter((c) => c.method === 'PUT').map((c) => [c.offset, c.size]);
    expect(putSizes).toEqual([
      [0, 16 - 2], // 14 > 6 → 413, halve 16 → 8
      [0, 8], // 8 > 6 → 413, halve 8 → 4
      [0, 4], // ok
      [4, 4], // ok
      [8, 4], // ok
      [12, 2], // ok
    ]);
    expect(Array.from(hub.received())).toEqual(
      Array.from(new Uint8Array(await file.arrayBuffer()))
    );
  });

  it('stops halving at the 1 MiB floor and fails if 413 persists', async () => {
    _setUploadTestConfig({ retryDelayMs: 0, maxBackoffMs: 0, minChunkBytes: MIN_CHUNK_BYTES });
    const hub = createFakeHub({
      chunkBytes: 2 * MIN_CHUNK_BYTES,
      proxyLimitBytes: 512 * 1024, // below 1 MiB floor
    });
    // Use a lightweight blob-like object so we don't allocate 2 MiB in the unit test.
    const fakeBlob = {
      size: 2 * MIN_CHUNK_BYTES,
      type: 'application/octet-stream',
      name: 'big.bin',
      slice: (start: number, end: number) => new Blob([new Uint8Array(end - start)]),
    } as unknown as File;

    const err = await uploadFileChunked('/api/v1/projects/p1/workspace/uploads', fakeBlob).catch(
      (e: unknown) => e
    );
    expect(err).toBeInstanceOf(UploadHttpError);
    expect((err as UploadHttpError).status).toBe(413);
    const putSizes = hub.calls.filter((c) => c.method === 'PUT').map((c) => c.size);
    // Tried 2 MiB, halved to 1 MiB (floor), failed at 1 MiB.
    expect(putSizes).toEqual([2 * MIN_CHUNK_BYTES, MIN_CHUNK_BYTES]);
    expect(hub.calls.some((c) => c.method === 'DELETE')).toBe(true);
  });

  it('resumes from error.details.received on 409 offset_mismatch', async () => {
    const file = makeFile(30);
    const fileBytes = new Uint8Array(await file.arrayBuffer());
    const hub = createFakeHub({
      chunkBytes: 10,
      onChunk: (callNum) => {
        // Simulate a lost response for chunk 0: server already holds bytes [0, 10).
        if (callNum === 1) hub.setReceived(fileBytes.slice(0, 10));
      },
      failChunkCalls: {
        1: {
          kind: 'status',
          status: 409,
          code: 'offset_mismatch',
          message: 'Expected offset 10, got 0',
          details: { received: 10 },
        },
      },
    });

    const res = await uploadFileChunked('/api/v1/projects/p1/workspace/uploads', file);
    expect(res.ok).toBe(true);
    expect(hub.calls.filter((c) => c.method === 'PUT').map((c) => c.offset)).toEqual([0, 10, 20]);
    expect(Array.from(hub.received())).toEqual(Array.from(fileBytes));
  });

  it('backs off and retries on 409 upload_busy', async () => {
    const hub = createFakeHub({
      chunkBytes: 10,
      failChunkCalls: {
        1: { kind: 'status', status: 409, code: 'upload_busy', message: 'busy' },
        2: { kind: 'status', status: 409, code: 'upload_busy', message: 'busy' },
      },
    });
    const res = await uploadFileChunked('/api/v1/projects/p1/workspace/uploads', makeFile(15));
    expect(res.ok).toBe(true);
    expect(hub.calls.filter((c) => c.method === 'PUT').map((c) => c.offset)).toEqual([0, 0, 0, 10]);
  });

  it('polls GET on 202 finalizing and replays complete once completed', async () => {
    const hub = createFakeHub({ chunkBytes: 10, finalizingPolls: 3 });
    const res = await uploadFileChunked('/api/v1/projects/p1/workspace/uploads', makeFile(10));
    expect(res.ok).toBe(true);
    const gets = hub.calls.filter((c) => c.method === 'GET');
    const completes = hub.calls.filter((c) => c.path.endsWith('/complete'));
    expect(gets.length).toBe(3);
    expect(completes.length).toBe(2);
  });

  it('retries network errors with exponential backoff up to expiresAt', async () => {
    let clock = 1_000_000;
    _setUploadTestConfig({
      retryDelayMs: 100,
      maxBackoffMs: 1000,
      minChunkBytes: 4,
      now: () => clock,
    });
    // Fail twice with network error, then succeed.
    const hub = createFakeHub({
      chunkBytes: 10,
      expiresInMs: 60_000,
      now: () => clock,
      failChunkCalls: {
        1: { kind: 'network' },
        2: { kind: 'network' },
      },
    });

    // Make setTimeout advance our fake clock immediately.
    vi.spyOn(globalThis, 'setTimeout').mockImplementation(((cb: () => void, ms?: number) => {
      clock += ms ?? 0;
      cb();
      return 0 as unknown as ReturnType<typeof setTimeout>;
    }) as typeof setTimeout);

    const res = await uploadFileChunked('/api/v1/projects/p1/workspace/uploads', makeFile(10));
    expect(res.ok).toBe(true);
    expect(hub.calls.filter((c) => c.method === 'PUT').length).toBe(3);
    // Exponential backoff: 100ms + 200ms = 300ms elapsed.
    expect(clock).toBe(1_000_300);
  });

  it('stops retrying network errors once expiresAt is reached', async () => {
    let clock = 1_000_000;
    _setUploadTestConfig({
      retryDelayMs: 500,
      maxBackoffMs: 2000,
      minChunkBytes: 4,
      now: () => clock,
    });
    createFakeHub({
      chunkBytes: 10,
      expiresInMs: 1000,
      now: () => clock,
      failChunkCalls: {
        1: { kind: 'network' },
        2: { kind: 'network' },
        3: { kind: 'network' },
      },
    });
    vi.spyOn(globalThis, 'setTimeout').mockImplementation(((cb: () => void, ms?: number) => {
      clock += ms ?? 0;
      cb();
      return 0 as unknown as ReturnType<typeof setTimeout>;
    }) as typeof setTimeout);

    await expect(
      uploadFileChunked('/api/v1/projects/p1/workspace/uploads', makeFile(10))
    ).rejects.toThrow('Failed to fetch');
  });

  it('retries plain 404 during active session for up to 60 s (rolling updates, §5)', async () => {
    let clock = 1_000_000;
    _setUploadTestConfig({
      retryDelayMs: 1000,
      maxBackoffMs: 10_000,
      rollout404WindowMs: 60_000,
      minChunkBytes: 4,
      now: () => clock,
    });
    vi.spyOn(globalThis, 'setTimeout').mockImplementation(((cb: () => void, ms?: number) => {
      clock += ms ?? 0;
      cb();
      return 0 as unknown as ReturnType<typeof setTimeout>;
    }) as typeof setTimeout);

    const hub = createFakeHub({
      chunkBytes: 10,
      now: () => clock,
      rollout404ChunkCalls: 3, // 3 404s (1s + 2s + 4s = 7s < 60s), then 200
    });
    const res = await uploadFileChunked('/api/v1/projects/p1/workspace/uploads', makeFile(10));
    expect(res.ok).toBe(true);
    expect(hub.calls.filter((c) => c.method === 'PUT').length).toBe(4);
  });

  it('fails immediately on 404 experiment_disabled without retrying', async () => {
    const hub = createFakeHub({
      chunkBytes: 10,
      failChunkCalls: {
        1: {
          kind: 'status',
          status: 404,
          code: 'experiment_disabled',
          message: 'experiment_disabled: hub.large_uploads is off',
        },
      },
    });

    const err = await uploadFileChunked(
      '/api/v1/projects/p1/workspace/uploads',
      makeFile(10)
    ).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(UploadHttpError);
    expect((err as UploadHttpError).code).toBe('experiment_disabled');
    expect((err as Error).message).toBe('Large uploads were disabled.');
    expect(hub.calls.filter((c) => c.method === 'PUT').length).toBe(1);
  });

  it('sends DELETE on user cancel via AbortSignal and throws UploadCancelledError', async () => {
    const controller = new AbortController();
    const hub = createFakeHub({
      chunkBytes: 10,
      onChunk: (callNum) => {
        if (callNum === 2) controller.abort();
      },
    });

    await expect(
      uploadFileChunked('/api/v1/projects/p1/workspace/uploads', makeFile(30), {
        signal: controller.signal,
      })
    ).rejects.toBeInstanceOf(UploadCancelledError);

    expect(hub.calls.some((c) => c.method === 'DELETE')).toBe(true);
    expect(hub.getState()).toBe('aborted');
  });

  it('retries DELETE on 409 upload_busy until 204 when cancelled mid-chunk', async () => {
    const controller = new AbortController();
    const hub = createFakeHub({
      chunkBytes: 10,
      busyDeleteCalls: 2,
      onChunk: (callNum) => {
        if (callNum === 1) controller.abort();
      },
    });

    await expect(
      uploadFileChunked('/api/v1/projects/p1/workspace/uploads', makeFile(20), {
        signal: controller.signal,
      })
    ).rejects.toBeInstanceOf(UploadCancelledError);

    expect(hub.calls.filter((c) => c.method === 'DELETE').length).toBe(3);
    expect(hub.getState()).toBe('aborted');
  });

  it('bounds DELETE retries on persistent 409 upload_busy to abortWindowMs', async () => {
    let clock = 1_000_000;
    _setUploadTestConfig({
      retryDelayMs: 0,
      maxBackoffMs: 0,
      abortRetryDelayMs: 200,
      abortMaxBackoffMs: 1000,
      abortWindowMs: 1500,
      minChunkBytes: 4,
      now: () => clock,
    });
    vi.spyOn(globalThis, 'setTimeout').mockImplementation(((cb: () => void, ms?: number) => {
      clock += ms ?? 0;
      cb();
      return 0 as unknown as ReturnType<typeof setTimeout>;
    }) as typeof setTimeout);

    const controller = new AbortController();
    const hub = createFakeHub({
      chunkBytes: 10,
      busyDeleteCalls: 99,
      now: () => clock,
      onChunk: (callNum) => {
        if (callNum === 1) controller.abort();
      },
    });

    await expect(
      uploadFileChunked('/api/v1/projects/p1/workspace/uploads', makeFile(20), {
        signal: controller.signal,
      })
    ).rejects.toBeInstanceOf(UploadCancelledError);

    // 200 + 400 + 800 = 1400ms (4 attempts total); next 1000ms would exceed 1500ms window.
    expect(hub.calls.filter((c) => c.method === 'DELETE').length).toBe(4);
    expect(clock).toBe(1_001_400);
  });

  it('sends DELETE (and retries upload_busy) when cancelled during complete', async () => {
    const controller = new AbortController();
    const hub = createFakeHub({
      chunkBytes: 10,
      busyDeleteCalls: 1,
      onComplete: () => {
        controller.abort();
      },
    });

    await expect(
      uploadFileChunked('/api/v1/projects/p1/workspace/uploads', makeFile(10), {
        signal: controller.signal,
      })
    ).rejects.toBeInstanceOf(UploadCancelledError);

    expect(hub.calls.filter((c) => c.method === 'DELETE').length).toBe(2);
    expect(hub.getState()).toBe('aborted');
  });

  it('adapts chunk size down on slow links to target ~30 s per chunk (§3.2)', async () => {
    let clock = 0;
    _setUploadTestConfig({
      retryDelayMs: 0,
      maxBackoffMs: 0,
      minChunkBytes: 4,
      slowLinkTargetMs: 30_000,
      now: () => clock,
    });
    // First chunk of 20 bytes takes 60 s (2× slower than target 30 s) → shrinks to 10 bytes.
    const hub = createFakeHub({
      chunkBytes: 20,
      now: () => clock,
      onChunk: (callNum) => {
        clock += callNum === 1 ? 60_000 : 15_000;
      },
    });
    const file = makeFile(40);
    const res = await uploadFileChunked('/api/v1/projects/p1/workspace/uploads', file);
    expect(res.ok).toBe(true);

    const putSizes = hub.calls.filter((c) => c.method === 'PUT').map((c) => c.size);
    expect(putSizes).toEqual([20, 10, 10]);
  });

  it('slow-link adaptation never drops non-final chunks below the 1 MiB floor', async () => {
    let clock = 0;
    _setUploadTestConfig({
      retryDelayMs: 0,
      maxBackoffMs: 0,
      minChunkBytes: MIN_CHUNK_BYTES,
      slowLinkTargetMs: 30_000,
      now: () => clock,
    });
    // Server chunkBytes = 2 MiB; file = 3 MiB + 123 B.
    // First chunk of 2 MiB takes 3,000 s (100x slower than 30 s target) →
    // raw proportional target would be ~20 KiB, which must clamp at 1 MiB.
    const twoMiB = 2 * MIN_CHUNK_BYTES;
    const tail = 123;
    const hub = createFakeHub({
      chunkBytes: twoMiB,
      now: () => clock,
      onChunk: () => {
        clock += 3_000_000;
      },
    });
    const file = makeFile(twoMiB + MIN_CHUNK_BYTES + tail);
    const res = await uploadFileChunked('/api/v1/projects/p1/workspace/uploads', file);
    expect(res.ok).toBe(true);

    const putSizes = hub.calls.filter((c) => c.method === 'PUT').map((c) => c.size);
    expect(putSizes).toEqual([twoMiB, MIN_CHUNK_BYTES, tail]);
  });

  it('treats 400 chunk_too_small as a terminal client error without retrying', async () => {
    const hub = createFakeHub({
      chunkBytes: 10,
      failChunkCalls: {
        1: {
          kind: 'status',
          status: 400,
          code: 'chunk_too_small',
          message: 'Non-final chunk size is below minimum',
          details: { minChunkBytes: MIN_CHUNK_BYTES },
        },
      },
    });
    let err: unknown;
    try {
      await uploadFileChunked('/api/v1/projects/p1/workspace/uploads', makeFile(20));
    } catch (e) {
      err = e;
    }
    expect(err).toBeInstanceOf(UploadHttpError);
    expect((err as UploadHttpError).status).toBe(400);
    expect((err as UploadHttpError).code).toBe('chunk_too_small');
    expect(hub.calls.filter((c) => c.method === 'PUT').length).toBe(1);
  });

  it('uploadWorkspaceFiles uses single multipart request when ≤ chunkBytes, chunked when larger, and falls back on proxy 413', async () => {
    // Small file ≤ chunkBytes (2048) → single POST to /files
    const hub1 = createFakeHub({ chunkBytes: 2048 });
    await uploadWorkspaceFiles(
      '/api/v1/projects/p1/workspace/files',
      '/api/v1/projects/p1/workspace/uploads',
      [{ path: 'small.txt', file: makeFile(100, 'small.txt') }],
      { chunkBytes: 2048 }
    );
    expect(hub1.calls.map((c) => [c.method, c.path])).toEqual([
      ['POST', '/api/v1/projects/p1/workspace/files'],
    ]);

    // Large file > chunkBytes → chunked session against /uploads
    const hub2 = createFakeHub({ chunkBytes: 10 });
    await uploadWorkspaceFiles(
      '/api/v1/projects/p1/workspace/files',
      '/api/v1/projects/p1/workspace/uploads',
      [{ path: 'big.bin', file: makeFile(25, 'big.bin') }],
      { chunkBytes: 10 }
    );
    expect(hub2.calls[0].path).toBe('/api/v1/projects/p1/workspace/uploads');
    expect(hub2.calls.at(-1)?.path).toBe(
      '/api/v1/projects/p1/workspace/uploads/upl_test123/complete'
    );

    // Single request hits proxy 413 → halves chunk size and falls back to chunked
    const hub3 = createFakeHub({ chunkBytes: 2048, proxyLimitBytes: 1024 });
    await uploadWorkspaceFiles(
      '/api/v1/projects/p1/workspace/files',
      '/api/v1/projects/p1/workspace/uploads',
      [{ path: 'med.bin', file: makeFile(1100, 'med.bin') }],
      { chunkBytes: 4096 }
    );
    expect(hub3.calls[0]).toMatchObject({
      method: 'POST',
      path: '/api/v1/projects/p1/workspace/files',
    });
    expect(hub3.calls[1]).toMatchObject({
      method: 'POST',
      path: '/api/v1/projects/p1/workspace/uploads',
    });
    expect(hub3.calls.at(-1)?.path).toBe(
      '/api/v1/projects/p1/workspace/uploads/upl_test123/complete'
    );
  });

  it('uploadChatAttachments uses single request when ≤ chunkBytes and chunked with concurrency 2 when larger', async () => {
    // Small file ≤ chunkBytes → single POST /api/v1/chat/attachments
    const smallCalls: Array<{ method: string; path: string; projectId: string | null }> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((input: string | URL | Request, init?: RequestInit) => {
        const url = new URL(requestUrl(input), 'http://hub.test');
        const fd = init?.body as FormData;
        smallCalls.push({
          method: (init?.method ?? 'GET').toUpperCase(),
          path: url.pathname,
          projectId: fd?.get('project_id') as string | null,
        });
        return Promise.resolve(
          json(
            {
              attachments: [
                { id: 'att-s', name: 'small.txt', mime: 'text/plain', size: 100, url: '/u/att-s' },
              ],
            },
            201
          )
        );
      })
    );

    const smallRes = await uploadChatAttachments([makeFile(100, 'small.txt')], {
      projectId: 'proj-1',
      chunkBytes: 4096,
    });
    expect(smallCalls).toEqual([
      { method: 'POST', path: '/api/v1/chat/attachments', projectId: 'proj-1' },
    ]);
    expect(smallRes.attachments).toHaveLength(1);
    expect(smallRes.attachments[0].id).toBe('att-s');

    // 4 files exceeding chunkBytes → 4 chunked sessions with max concurrency 2
    let activeSessions = 0;
    let maxConcurrent = 0;
    let nextSid = 1;
    const startPayloads: Array<Record<string, unknown>> = [];
    const sessionFileNames = new Map<string, string>();
    const sessionReceived = new Map<string, number>();

    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: string | URL | Request, init?: RequestInit) => {
        const url = new URL(requestUrl(input), 'http://hub.test');
        const method = (init?.method ?? 'GET').toUpperCase();

        if (url.pathname === '/api/v1/chat/attachments/uploads' && method === 'POST') {
          activeSessions++;
          maxConcurrent = Math.max(maxConcurrent, activeSessions);
          const parsed = JSON.parse(typeof init?.body === 'string' ? init.body : '{}') as Record<
            string,
            unknown
          >;
          startPayloads.push(parsed);
          const sid = `upl_chat_${nextSid++}`;
          sessionFileNames.set(sid, String(parsed.name));
          sessionReceived.set(sid, 0);
          return json(
            {
              id: sid,
              transport: 'hub_chunked',
              chunkBytes: 10,
              maxBytes: 1000,
              received: 0,
              expiresAt: new Date(Date.now() + 3600_000).toISOString(),
            },
            201
          );
        }

        if (method === 'PUT' && url.pathname.startsWith('/api/v1/chat/attachments/uploads/')) {
          const sid = url.pathname.split('/').pop()!;
          const chunk = init?.body as Blob;
          // Yield to microtask/timer so concurrent workers overlap cleanly.
          await new Promise((r) => setTimeout(r, 5));
          const nextOff = (sessionReceived.get(sid) ?? 0) + chunk.size;
          sessionReceived.set(sid, nextOff);
          return json({
            received: nextOff,
            expiresAt: new Date(Date.now() + 3600_000).toISOString(),
          });
        }

        if (method === 'POST' && url.pathname.endsWith('/complete')) {
          const parts = url.pathname.split('/');
          const sid = parts[parts.length - 2];
          activeSessions--;
          const name = sessionFileNames.get(sid) ?? 'file';
          const size = sessionReceived.get(sid) ?? 0;
          return json({
            id: `att_${sid}`,
            name,
            mime: 'application/octet-stream',
            size,
            url: `/api/v1/chat/attachments/att_${sid}`,
          });
        }

        return new Response('unexpected', { status: 500 });
      })
    );

    const progress: Array<[number, number]> = [];
    const batch = [
      makeFile(15, 'f1.bin'),
      makeFile(15, 'f2.bin'),
      makeFile(15, 'f3.bin'),
      makeFile(15, 'f4.bin'),
    ];
    const res = await uploadChatAttachments(batch, {
      projectId: 'proj-1',
      chunkBytes: 10,
      onProgress: (sent, total) => progress.push([sent, total]),
    });

    expect(maxConcurrent).toBe(2);
    expect(startPayloads).toHaveLength(4);
    expect(startPayloads.every((p) => p.projectId === 'proj-1')).toBe(true);
    expect(res.failures).toEqual([]);
    expect(res.attachments.map((a) => a.name)).toEqual(['f1.bin', 'f2.bin', 'f3.bin', 'f4.bin']);
    expect(progress.at(-1)).toEqual([60, 60]);
  });

  it('uploadChatAttachments surfaces clear errors for artifact_attachments_required, disallowed_media_type, large_uploads_unsupported_storage, and experiment_disabled', async () => {
    const stubStartError = (status: number, code: string, message?: string): void => {
      vi.stubGlobal(
        'fetch',
        vi.fn(() =>
          Promise.resolve(json({ error: { code, ...(message ? { message } : {}) } }, status))
        )
      );
    };

    // 409 artifact_attachments_required with a file over the legacy limit → throws UploadHttpError without falling back
    stubStartError(409, 'artifact_attachments_required');
    await expect(
      uploadChatAttachments([makeFile(20, 'big.bin')], { chunkBytes: 10, legacyMaxFileSize: 15 })
    ).rejects.toMatchObject({
      name: 'UploadHttpError',
      code: 'artifact_attachments_required',
      message: expect.stringContaining('artifact-backed attachments'),
    });

    // 501 large_uploads_unsupported_storage → throws UploadHttpError with clear message
    stubStartError(501, 'large_uploads_unsupported_storage');
    await expect(
      uploadChatAttachments([makeFile(20, 'big.bin')], { chunkBytes: 10 })
    ).rejects.toMatchObject({
      name: 'UploadHttpError',
      code: 'large_uploads_unsupported_storage',
      message: expect.stringContaining('blob storage does not support'),
    });

    // 404 experiment_disabled → throws UploadHttpError with "Large uploads were disabled."
    stubStartError(404, 'experiment_disabled');
    await expect(
      uploadChatAttachments([makeFile(20, 'big.bin')], { chunkBytes: 10 })
    ).rejects.toMatchObject({
      name: 'UploadHttpError',
      code: 'experiment_disabled',
      message: 'Large uploads were disabled.',
    });

    // 400 disallowed_media_type at first chunk → recorded as per-file failure without failing sibling files
    let sidSeq = 1;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: string | URL | Request, init?: RequestInit) => {
        const url = new URL(requestUrl(input), 'http://hub.test');
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.pathname === '/api/v1/chat/attachments/uploads' && method === 'POST') {
          const body = JSON.parse(typeof init?.body === 'string' ? init.body : '{}') as {
            name: string;
          };
          const sid = body.name === 'bad.exe' ? 'upl_bad' : `upl_ok_${sidSeq++}`;
          return Promise.resolve(
            json(
              {
                id: sid,
                transport: 'hub_chunked',
                chunkBytes: 10,
                maxBytes: 1000,
                received: 0,
                expiresAt: new Date(Date.now() + 3600_000).toISOString(),
              },
              201
            )
          );
        }
        if (method === 'PUT' && url.pathname.endsWith('/upl_bad')) {
          return Promise.resolve(
            json(
              {
                error: {
                  code: 'disallowed_media_type',
                  message: 'Executable files are not allowed',
                },
              },
              400
            )
          );
        }
        if (method === 'DELETE') {
          return Promise.resolve(new Response(null, { status: 204 }));
        }
        if (method === 'PUT') {
          const chunk = init?.body as Blob;
          const off = Number(url.searchParams.get('offset') ?? '0');
          return Promise.resolve(
            json({
              received: off + chunk.size,
              expiresAt: new Date(Date.now() + 3600_000).toISOString(),
            })
          );
        }
        if (method === 'POST' && url.pathname.endsWith('/complete')) {
          return Promise.resolve(
            json({
              id: 'att_good',
              name: 'good.txt',
              mime: 'text/plain',
              size: 15,
              url: '/api/v1/chat/attachments/att_good',
            })
          );
        }
        return Promise.resolve(new Response('unexpected', { status: 500 }));
      })
    );

    const mixed = await uploadChatAttachments([makeFile(15, 'bad.exe'), makeFile(15, 'good.txt')], {
      chunkBytes: 10,
    });
    expect(mixed.attachments).toHaveLength(1);
    expect(mixed.attachments[0].name).toBe('good.txt');
    expect(mixed.failures).toEqual([
      { name: 'bad.exe', error: 'Executable files are not allowed' },
    ]);
  });

  it('uploadChatAttachments falls back to legacy multipart on 409 artifact_attachments_required for 3 × 5 MiB and errors when a file exceeds the legacy limit', async () => {
    const fiveMiB = 5 * 1024 * 1024;
    const elevenMiB = 11 * 1024 * 1024;
    const sizedFile = (bytes: number, name: string): File => {
      const f = new File(['x'], name, { type: 'application/octet-stream' });
      Object.defineProperty(f, 'size', { value: bytes });
      return f;
    };

    // Case 1: 3 × 5 MiB (= 15 MiB > 8 MiB chunkBytes) with artifacts off → falls back to legacy POST /api/v1/chat/attachments
    const calls1: Array<{ method: string; path: string }> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((input: string | URL | Request, init?: RequestInit) => {
        const url = new URL(requestUrl(input), 'http://hub.test');
        const method = (init?.method ?? 'GET').toUpperCase();
        calls1.push({ method, path: url.pathname });
        if (url.pathname === '/api/v1/chat/attachments/uploads' && method === 'POST') {
          return Promise.resolve(
            json(
              {
                error: {
                  code: 'artifact_attachments_required',
                  message: 'Large chat attachments require hub.attachment_artifacts',
                },
              },
              409
            )
          );
        }
        if (url.pathname === '/api/v1/chat/attachments' && method === 'POST') {
          return Promise.resolve(
            json(
              {
                attachments: [
                  {
                    id: 'a1',
                    name: 'f1.bin',
                    mime: 'application/octet-stream',
                    size: fiveMiB,
                    url: '/u/a1',
                  },
                  {
                    id: 'a2',
                    name: 'f2.bin',
                    mime: 'application/octet-stream',
                    size: fiveMiB,
                    url: '/u/a2',
                  },
                  {
                    id: 'a3',
                    name: 'f3.bin',
                    mime: 'application/octet-stream',
                    size: fiveMiB,
                    url: '/u/a3',
                  },
                ],
                failures: [],
              },
              201
            )
          );
        }
        return Promise.resolve(new Response('unexpected', { status: 500 }));
      })
    );

    const res = await uploadChatAttachments(
      [sizedFile(fiveMiB, 'f1.bin'), sizedFile(fiveMiB, 'f2.bin'), sizedFile(fiveMiB, 'f3.bin')],
      { projectId: 'proj-1' }
    );
    expect(res.failures).toEqual([]);
    expect(res.attachments.map((a) => a.id)).toEqual(['a1', 'a2', 'a3']);
    expect(calls1.some((c) => c.path === '/api/v1/chat/attachments/uploads')).toBe(true);
    expect(calls1.filter((c) => c.path === '/api/v1/chat/attachments')).toHaveLength(1);

    // Case 2: 1 × 11 MiB (exceeds 10 MiB legacy limit) → does NOT call legacy endpoint, rejects with clear error
    const calls2: Array<{ method: string; path: string }> = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((input: string | URL | Request, init?: RequestInit) => {
        const url = new URL(requestUrl(input), 'http://hub.test');
        const method = (init?.method ?? 'GET').toUpperCase();
        calls2.push({ method, path: url.pathname });
        return Promise.resolve(
          json(
            {
              error: {
                code: 'artifact_attachments_required',
                message: 'Large chat attachments require hub.attachment_artifacts',
              },
            },
            409
          )
        );
      })
    );

    await expect(
      uploadChatAttachments([sizedFile(elevenMiB, 'too-big.bin')], { projectId: 'proj-1' })
    ).rejects.toMatchObject({
      name: 'UploadHttpError',
      code: 'artifact_attachments_required',
      message: 'Large chat attachments require hub.attachment_artifacts',
    });
    expect(calls2.filter((c) => c.path === '/api/v1/chat/attachments')).toHaveLength(0);
  });

  it('fails cleanly without looping when 413 chunk_too_large specifies chunkBytes below MIN_CHUNK_BYTES (D1)', async () => {
    _setUploadTestConfig({ retryDelayMs: 0, maxBackoffMs: 0, minChunkBytes: MIN_CHUNK_BYTES });
    let putCalls = 0;
    let deleteCalls = 0;

    vi.stubGlobal(
      'fetch',
      vi.fn((input: string | URL | Request, init?: RequestInit) => {
        const url = new URL(requestUrl(input), 'http://hub.test');
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.pathname.endsWith('/uploads') && method === 'POST') {
          return Promise.resolve(
            json(
              {
                id: 'upl_d1',
                transport: 'hub_chunked',
                chunkBytes: 2 * MIN_CHUNK_BYTES,
                maxBytes: 1 << 30,
                received: 0,
                expiresAt: new Date(Date.now() + 3600_000).toISOString(),
              },
              201
            )
          );
        }
        if (method === 'PUT') {
          putCalls++;
          if (putCalls > 10) {
            return Promise.resolve(
              json(
                {
                  error: {
                    code: 'test_loop_guard',
                    message: 'infinite loop detected on 413 chunk_too_large',
                  },
                },
                400
              )
            );
          }
          return Promise.resolve(
            json(
              {
                error: {
                  code: 'chunk_too_large',
                  message: 'Chunk exceeds server limit',
                  details: { chunkBytes: 512 * 1024 },
                },
              },
              413
            )
          );
        }
        if (method === 'DELETE') {
          deleteCalls++;
          return Promise.resolve(new Response(null, { status: 204 }));
        }
        return Promise.resolve(new Response('unexpected', { status: 500 }));
      })
    );

    const fakeBlob = {
      size: 2 * MIN_CHUNK_BYTES,
      type: 'application/octet-stream',
      name: 'big.bin',
      slice: (start: number, end: number) => new Blob([new Uint8Array(end - start)]),
    } as unknown as File;

    const err = await uploadFileChunked('/api/v1/projects/p1/workspace/uploads', fakeBlob).catch(
      (e: unknown) => e
    );
    expect(err).toBeInstanceOf(UploadHttpError);
    expect((err as UploadHttpError).status).toBe(413);
    expect((err as UploadHttpError).code).toBe('chunk_too_large');
    expect(putCalls).toBe(1);
    expect(deleteCalls).toBe(1);
  });

  it('enforces a minimum retry delay on 429/5xx with Retry-After: 0 or past HTTP-date (D2)', async () => {
    let clock = 1_000_000;
    const delays: number[] = [];
    _setUploadTestConfig({
      retryDelayMs: 500,
      maxBackoffMs: 4000,
      minChunkBytes: 4,
      now: () => clock,
    });
    vi.spyOn(globalThis, 'setTimeout').mockImplementation(((cb: () => void, ms?: number) => {
      delays.push(ms ?? 0);
      clock += ms ?? 0;
      cb();
      return 0 as unknown as ReturnType<typeof setTimeout>;
    }) as typeof setTimeout);

    let putCalls = 0;
    let completeCalls = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: string | URL | Request, init?: RequestInit) => {
        const url = new URL(requestUrl(input), 'http://hub.test');
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.pathname.endsWith('/uploads') && method === 'POST') {
          return Promise.resolve(
            json(
              {
                id: 'upl_d2',
                transport: 'hub_chunked',
                chunkBytes: 10,
                maxBytes: 1000,
                received: 0,
                expiresAt: new Date(clock + 60_000).toISOString(),
              },
              201
            )
          );
        }
        if (method === 'PUT') {
          putCalls++;
          if (putCalls === 1) {
            return Promise.resolve(
              json({ error: { code: 'rate_limited', message: 'slow down' } }, 429, {
                'Retry-After': '0',
              })
            );
          }
          if (putCalls === 2) {
            return Promise.resolve(
              json({ error: { code: 'unavailable', message: 'try later' } }, 503, {
                'Retry-After': 'Thu, 01 Jan 1970 00:00:00 GMT',
              })
            );
          }
          return Promise.resolve(
            json({ received: 10, expiresAt: new Date(clock + 60_000).toISOString() })
          );
        }
        if (method === 'POST' && url.pathname.endsWith('/complete')) {
          completeCalls++;
          if (completeCalls === 1) {
            return Promise.resolve(
              json({ error: { code: 'rate_limited', message: 'slow down' } }, 429, {
                'Retry-After': '0',
              })
            );
          }
          if (completeCalls === 2) {
            return Promise.resolve(
              json({ error: { code: 'unavailable', message: 'try later' } }, 503, {
                'Retry-After': 'Thu, 01 Jan 1970 00:00:00 GMT',
              })
            );
          }
          return Promise.resolve(json({ path: 'test.bin', size: 10 }));
        }
        return Promise.resolve(new Response('unexpected', { status: 500 }));
      })
    );

    const res = await uploadFileChunked('/api/v1/projects/p1/workspace/uploads', makeFile(10));
    expect(res.ok).toBe(true);
    expect(delays).toEqual([500, 500, 500, 500]);
    expect(clock).toBe(1_002_000);
  });

  it('uses notFoundAttempt backoff on 404 during finalization polling without overrunning rollout404WindowMs (D3)', async () => {
    let clock = 1_000_000;
    const delays: number[] = [];
    _setUploadTestConfig({
      retryDelayMs: 1000,
      maxBackoffMs: 10_000,
      rollout404WindowMs: 15_000,
      minChunkBytes: 4,
      now: () => clock,
    });
    vi.spyOn(globalThis, 'setTimeout').mockImplementation(((cb: () => void, ms?: number) => {
      delays.push(ms ?? 0);
      clock += ms ?? 0;
      cb();
      return 0 as unknown as ReturnType<typeof setTimeout>;
    }) as typeof setTimeout);

    let getCalls = 0;
    let first404Clock: number | null = null;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: string | URL | Request, init?: RequestInit) => {
        const url = new URL(requestUrl(input), 'http://hub.test');
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.pathname.endsWith('/uploads') && method === 'POST') {
          return Promise.resolve(
            json(
              {
                id: 'upl_d3_404',
                transport: 'hub_chunked',
                chunkBytes: 10,
                maxBytes: 1000,
                received: 0,
                expiresAt: new Date(clock + 120_000).toISOString(),
              },
              201
            )
          );
        }
        if (method === 'PUT') {
          return Promise.resolve(
            json({ received: 10, expiresAt: new Date(clock + 120_000).toISOString() })
          );
        }
        if (method === 'POST' && url.pathname.endsWith('/complete')) {
          return Promise.resolve(json({ state: 'finalizing' }, 202));
        }
        if (method === 'GET') {
          getCalls++;
          // First 4 polls stay finalizing so pollAttempt reaches the 10 s cap.
          if (getCalls <= 4) {
            return Promise.resolve(
              json({
                id: 'upl_d3_404',
                state: 'finalizing',
                received: 10,
                declaredSize: 10,
                expiresAt: new Date(clock + 120_000).toISOString(),
              })
            );
          }
          if (first404Clock === null) first404Clock = clock;
          return Promise.resolve(new Response('Not Found', { status: 404 }));
        }
        return Promise.resolve(new Response('unexpected', { status: 500 }));
      })
    );

    const err = await uploadFileChunked(
      '/api/v1/projects/p1/workspace/uploads',
      makeFile(10)
    ).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(UploadHttpError);
    expect((err as UploadHttpError).status).toBe(404);
    expect(first404Clock).not.toBeNull();
    // Elapsed time since first 404 must stay strictly within rollout404WindowMs (15 s):
    // 1 s + 2 s + 4 s = 7 s; next 8 s would reach 15 s and stop.
    expect(clock - first404Clock!).toBe(7000);
    expect(delays.slice(5)).toEqual([1000, 2000, 4000]);
  });

  it('honours Retry-After during finalization polling and clamps Retry-After: 0 to retryDelayMs (D3)', async () => {
    let clock = 1_000_000;
    const delays: number[] = [];
    _setUploadTestConfig({
      retryDelayMs: 500,
      maxBackoffMs: 4000,
      minChunkBytes: 4,
      now: () => clock,
    });
    vi.spyOn(globalThis, 'setTimeout').mockImplementation(((cb: () => void, ms?: number) => {
      delays.push(ms ?? 0);
      clock += ms ?? 0;
      cb();
      return 0 as unknown as ReturnType<typeof setTimeout>;
    }) as typeof setTimeout);

    let getCalls = 0;
    let completeCalls = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: string | URL | Request, init?: RequestInit) => {
        const url = new URL(requestUrl(input), 'http://hub.test');
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.pathname.endsWith('/uploads') && method === 'POST') {
          return Promise.resolve(
            json(
              {
                id: 'upl_d3_ra',
                transport: 'hub_chunked',
                chunkBytes: 10,
                maxBytes: 1000,
                received: 0,
                expiresAt: new Date(clock + 120_000).toISOString(),
              },
              201
            )
          );
        }
        if (method === 'PUT') {
          return Promise.resolve(
            json({ received: 10, expiresAt: new Date(clock + 120_000).toISOString() })
          );
        }
        if (method === 'POST' && url.pathname.endsWith('/complete')) {
          completeCalls++;
          if (completeCalls === 1) {
            return Promise.resolve(json({ state: 'finalizing' }, 202, { 'Retry-After': '3' }));
          }
          return Promise.resolve(json({ path: 'test.bin', size: 10 }));
        }
        if (method === 'GET') {
          getCalls++;
          if (getCalls === 1) {
            return Promise.resolve(
              json({ error: { code: 'rate_limited', message: 'slow down' } }, 429, {
                'Retry-After': '7',
              })
            );
          }
          if (getCalls === 2) {
            return Promise.resolve(
              json({ error: { code: 'unavailable', message: 'try later' } }, 503, {
                'Retry-After': '0',
              })
            );
          }
          return Promise.resolve(
            json({
              id: 'upl_d3_ra',
              state: 'completed',
              received: 10,
              declaredSize: 10,
              expiresAt: new Date(clock + 120_000).toISOString(),
            })
          );
        }
        return Promise.resolve(new Response('unexpected', { status: 500 }));
      })
    );

    const res = await uploadFileChunked('/api/v1/projects/p1/workspace/uploads', makeFile(10));
    expect(res.ok).toBe(true);
    expect(delays).toEqual([3000, 7000, 500]);
  });

  it('preserves backoff state across 202 -> uploading transitions in completeUpload (D3)', async () => {
    let clock = 1_000_000;
    const delays: number[] = [];
    _setUploadTestConfig({
      retryDelayMs: 100,
      maxBackoffMs: 1000,
      minChunkBytes: 4,
      now: () => clock,
    });
    vi.spyOn(globalThis, 'setTimeout').mockImplementation(((cb: () => void, ms?: number) => {
      delays.push(ms ?? 0);
      clock += ms ?? 0;
      cb();
      return 0 as unknown as ReturnType<typeof setTimeout>;
    }) as typeof setTimeout);

    let completeCalls = 0;
    let getCalls = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: string | URL | Request, init?: RequestInit) => {
        const url = new URL(requestUrl(input), 'http://hub.test');
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.pathname.endsWith('/uploads') && method === 'POST') {
          return Promise.resolve(
            json(
              {
                id: 'upl_d3_up',
                transport: 'hub_chunked',
                chunkBytes: 10,
                maxBytes: 1000,
                received: 0,
                expiresAt: new Date(clock + 120_000).toISOString(),
              },
              201
            )
          );
        }
        if (method === 'PUT') {
          return Promise.resolve(
            json({ received: 10, expiresAt: new Date(clock + 120_000).toISOString() })
          );
        }
        if (method === 'POST' && url.pathname.endsWith('/complete')) {
          completeCalls++;
          if (completeCalls === 1 || completeCalls === 2) {
            return Promise.resolve(json({ state: 'finalizing' }, 202));
          }
          if (completeCalls === 3) {
            return Promise.resolve(json({ error: { code: 'unavailable', message: 'busy' } }, 503));
          }
          if (completeCalls === 4) {
            return Promise.resolve(json({ state: 'finalizing' }, 202));
          }
          return Promise.resolve(json({ path: 'test.bin', size: 10 }));
        }
        if (method === 'GET') {
          getCalls++;
          const state = getCalls <= 2 ? 'uploading' : 'completed';
          return Promise.resolve(
            json({
              id: 'upl_d3_up',
              state,
              received: 10,
              declaredSize: 10,
              expiresAt: new Date(clock + 120_000).toISOString(),
            })
          );
        }
        return Promise.resolve(new Response('unexpected', { status: 500 }));
      })
    );

    const res = await uploadFileChunked('/api/v1/projects/p1/workspace/uploads', makeFile(10));
    expect(res.ok).toBe(true);
    // Cycle 1 (202 -> uploading): 100ms
    // Cycle 2 (202 -> uploading): 200ms (kept pollAttempt=1)
    // Cycle 3 (503 on complete): 400ms (attempt not reset on uploading)
    // Cycle 4 (202 -> completed): 400ms (kept pollAttempt=2)
    expect(delays).toEqual([100, 200, 400, 400]);
  });
});
