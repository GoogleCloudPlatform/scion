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

import { gzipSync } from 'node:zlib';
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import {
  AtifTooLargeError,
  MAX_ATIF_STEPS,
  TrajectoryApiError,
  buildAtifDownloadFilename,
  decodeAtifPayload,
  extractUnknownFields,
  fetchAndDecodeAtifFromSignedUrl,
  fetchTrajectoryRunSessions,
  fetchTrajectoryRuns,
  fetchTrajectorySessionDownload,
  filterAtifSteps,
  formatAtifCost,
  isGzipBytes,
  isSafeDownloadUrl,
  paginateAtifSteps,
  readBoundedResponseBytes,
  resolveEmbeddedSubagent,
  safeJsonPretty,
  truncateText,
} from './trajectory-atif.js';
import { ATIF_STEP_KNOWN_KEYS } from '../shared/atif-types.js';
import type { AtifStep, AtifTrajectory } from '../shared/atif-types.js';

function makeSampleTrajectory(stepCount = 2): AtifTrajectory {
  const steps: AtifStep[] = Array.from({ length: stepCount }, (_, idx) => ({
    step_id: idx + 1,
    source: idx % 2 === 0 ? 'user' : 'agent',
    message: `Step message ${idx + 1}`,
  }));
  return {
    schema_version: 'ATIF-v1.8',
    session_id: 'sess-1',
    agent: { name: 'claude-code', version: '1.0.0', model_name: 'claude-sonnet-4-5' },
    steps,
  };
}

describe('trajectory-atif utilities', () => {
  let fetchMock: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    fetchMock = vi.fn();
    vi.stubGlobal('fetch', fetchMock);
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  describe('API fetch wrappers', () => {
    it('fetches runs with opaque cursor and limit', async () => {
      fetchMock.mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            agent_id: 'agent-1',
            project_id: 'proj-1',
            runs: [],
            next_cursor: 'opaque-cursor-2',
            truncated: true,
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );

      const resp = await fetchTrajectoryRuns('agent-1', { limit: 25, cursor: 'opaque-cursor-1' });
      expect(resp.next_cursor).toBe('opaque-cursor-2');
      expect(resp.truncated).toBe(true);
      expect(fetchMock).toHaveBeenCalledWith(
        '/api/v1/agents/agent-1/trajectory/runs?limit=25&cursor=opaque-cursor-1',
        expect.objectContaining({ credentials: 'include' })
      );
    });

    it('classifies 403 and 404 responses on TrajectoryApiError', async () => {
      fetchMock.mockResolvedValueOnce(
        new Response(JSON.stringify({ error: { message: 'Forbidden' } }), {
          status: 403,
          headers: { 'Content-Type': 'application/json' },
        })
      );

      await expect(fetchTrajectoryRuns('agent-1')).rejects.toMatchObject({
        name: 'TrajectoryApiError',
        status: 403,
        kind: 'forbidden',
      } satisfies Partial<TrajectoryApiError>);

      fetchMock.mockResolvedValueOnce(
        new Response(JSON.stringify({ error: { message: 'Not found' } }), {
          status: 404,
          headers: { 'Content-Type': 'application/json' },
        })
      );

      await expect(fetchTrajectoryRunSessions('agent-1', 'run-1')).rejects.toMatchObject({
        name: 'TrajectoryApiError',
        status: 404,
        kind: 'not_found',
      } satisfies Partial<TrajectoryApiError>);
    });

    it('passes parser_version and inventory_seq when pinned on sessions and download requests', async () => {
      fetchMock
        .mockResolvedValueOnce(
          new Response(
            JSON.stringify({
              agent_id: 'agent-1',
              project_id: 'proj-1',
              run_id: 'run-1',
              conversion_status: 'converted',
              sessions: [],
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        )
        .mockResolvedValueOnce(
          new Response(
            JSON.stringify({
              agent_id: 'agent-1',
              run_id: 'run-1',
              session_id: 'sess-1',
              parser_version: 'p1',
              inventory_seq: 4,
              atif_schema_version: 'ATIF-v1.8',
              file_format: 'json',
              content_encoding: 'gzip',
              url: 'https://storage.example/signed?sig=1',
              method: 'GET',
              expires_at: '2026-12-01T02:00:00Z',
              content_type: 'application/gzip',
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );

      await fetchTrajectoryRunSessions('agent-1', 'run-1', {
        cursor: 'cur-1',
        parserVersion: 'p1',
        inventorySeq: 4,
      });
      expect(fetchMock).toHaveBeenNthCalledWith(
        1,
        '/api/v1/agents/agent-1/trajectory/runs/run-1/sessions?cursor=cur-1&parser_version=p1&inventory_seq=4',
        expect.any(Object)
      );

      await fetchTrajectorySessionDownload('agent-1', 'run-1', 'sess-1', {
        parserVersion: 'p1',
        inventorySeq: 4,
      });
      expect(fetchMock).toHaveBeenNthCalledWith(
        2,
        '/api/v1/agents/agent-1/trajectory/runs/run-1/sessions/sess-1/download?parser_version=p1&inventory_seq=4',
        expect.any(Object)
      );

      fetchMock.mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            agent_id: 'agent-1',
            run_id: 'run-1',
            session_id: 'sess-1',
            parser_version: 'p1',
            inventory_seq: 4,
            atif_schema_version: 'ATIF-v1.8',
            file_format: 'json',
            content_encoding: 'gzip',
            url: '/api/v1/agents/agent-1/trajectory/runs/run-1/sessions/sess-1/content?sig=1',
            method: 'GET',
            expires_at: '2026-12-01T02:00:00Z',
            content_type: 'application/gzip',
          }),
          { status: 200, headers: { 'Content-Type': 'application/json' } }
        )
      );
      await fetchTrajectorySessionDownload('agent-1', 'run-1', 'sess-1', {
        parserVersion: 'p1',
        inventorySeq: 4,
        mode: 'view',
      });
      expect(fetchMock).toHaveBeenNthCalledWith(
        3,
        '/api/v1/agents/agent-1/trajectory/runs/run-1/sessions/sess-1/download?parser_version=p1&inventory_seq=4&mode=view',
        expect.any(Object)
      );
    });
  });

  describe('isSafeDownloadUrl', () => {
    it('allows https, http, and root-relative paths while rejecting unsafe schemes', () => {
      expect(isSafeDownloadUrl('https://storage.googleapis.com/bucket/obj?sig=1')).toBe(true);
      expect(isSafeDownloadUrl('http://localhost:8080/api/v1/agents/a/content?sig=1')).toBe(true);
      expect(isSafeDownloadUrl('/api/v1/agents/a/content?sig=1')).toBe(true);

      expect(isSafeDownloadUrl('')).toBe(false);
      expect(isSafeDownloadUrl('//evil.example/payload')).toBe(false);
      expect(isSafeDownloadUrl('javascript:alert(1)')).toBe(false);
      expect(isSafeDownloadUrl('data:application/json,{}')).toBe(false);
    });
  });

  describe('decodeAtifPayload and signed URL fetch', () => {
    it('decompresses gzipped ATIF JSON', async () => {
      const traj = makeSampleTrajectory(3);
      const gz = gzipSync(Buffer.from(JSON.stringify(traj), 'utf-8'));
      expect(isGzipBytes(new Uint8Array(gz))).toBe(true);

      const decoded = await decodeAtifPayload(new Uint8Array(gz), 'gzip');
      expect(decoded.schemaVersion).toBe('ATIF-v1.8');
      expect(decoded.steps).toHaveLength(3);
      expect(decoded.steps[2].message).toBe('Step message 3');
    });

    it('handles transparently decoded plain JSON even when content_encoding is gzip', async () => {
      const traj = makeSampleTrajectory(1);
      const raw = new TextEncoder().encode(JSON.stringify(traj));
      expect(isGzipBytes(raw)).toBe(false);

      const decoded = await decodeAtifPayload(raw, 'gzip');
      expect(decoded.steps).toHaveLength(1);
    });

    it('handles identity JSON payloads', async () => {
      const traj = makeSampleTrajectory(2);
      const raw = new TextEncoder().encode(JSON.stringify(traj));
      const decoded = await decodeAtifPayload(raw, 'identity');
      expect(decoded.steps).toHaveLength(2);
    });

    it('enforces max decompressed size cap on gzip payloads with AtifTooLargeError', async () => {
      const traj = makeSampleTrajectory(20);
      const gz = gzipSync(Buffer.from(JSON.stringify(traj), 'utf-8'));
      await expect(decodeAtifPayload(new Uint8Array(gz), 'gzip', 64)).rejects.toMatchObject({
        name: 'AtifTooLargeError',
        reason: 'decompressed_size',
      } satisfies Partial<AtifTooLargeError>);
    });

    it('rejects a small gzip bomb containing more than MAX_ATIF_STEPS tiny steps', async () => {
      // Compresses to ~1 KiB and decompresses well under 32 MiB, but exceeds MAX_ATIF_STEPS.
      const tinySteps = new Array<string>(MAX_ATIF_STEPS + 500).fill('{}').join(',');
      const json = `{"steps":[${tinySteps}]}`;
      const gz = gzipSync(Buffer.from(json, 'utf-8'));
      expect(gz.byteLength).toBeLessThan(16 * 1024);

      await expect(decodeAtifPayload(new Uint8Array(gz), 'gzip')).rejects.toMatchObject({
        name: 'AtifTooLargeError',
        reason: 'step_count',
      } satisfies Partial<AtifTooLargeError>);
    });

    it('bounds compressed HTTP reads via Content-Length and streaming cancel', async () => {
      const declaredTooBig = new Response('small', {
        status: 200,
        headers: { 'Content-Length': '999999' },
      });
      await expect(readBoundedResponseBytes(declaredTooBig, 128)).rejects.toMatchObject({
        name: 'AtifTooLargeError',
        reason: 'compressed_size',
      } satisfies Partial<AtifTooLargeError>);

      let cancelled = false;
      const stream = new ReadableStream<Uint8Array>({
        pull(controller): void {
          controller.enqueue(new Uint8Array(64));
        },
        cancel(): void {
          cancelled = true;
        },
      });
      const streamedTooBig = new Response(stream, { status: 200 });
      await expect(readBoundedResponseBytes(streamedTooBig, 100)).rejects.toMatchObject({
        name: 'AtifTooLargeError',
        reason: 'compressed_size',
      } satisfies Partial<AtifTooLargeError>);
      expect(cancelled).toBe(true);
    });

    it('terminates Web Worker and rejects with parse_timeout when parsing hangs', async () => {
      let terminated = false;
      class HangingWorker {
        onmessage: ((e: MessageEvent) => void) | null = null;
        onerror: ((e: ErrorEvent) => void) | null = null;
        postMessage(): void {
          // Intentionally never responds to simulate a hung JSON.parse
        }
        terminate(): void {
          terminated = true;
        }
      }
      vi.stubGlobal('Worker', HangingWorker);

      const raw = new TextEncoder().encode(JSON.stringify(makeSampleTrajectory(1)));
      await expect(decodeAtifPayload(raw, 'identity', { timeoutMs: 25 })).rejects.toMatchObject({
        name: 'AtifTooLargeError',
        reason: 'parse_timeout',
      } satisfies Partial<AtifTooLargeError>);
      expect(terminated).toBe(true);
    });

    it('enforces maxNodes on in-process decode and propagates node_count from Web Worker', async () => {
      const extraBlob = Array.from({ length: 200 }, (_, i) => ({ idx: i }));
      const raw = new TextEncoder().encode(
        JSON.stringify({
          schema_version: 'ATIF-v1.8',
          steps: [{ step_id: 1, source: 'agent', extra: { blob: extraBlob } }],
        })
      );
      await expect(decodeAtifPayload(raw, 'identity', { maxNodes: 100 })).rejects.toMatchObject({
        name: 'AtifTooLargeError',
        reason: 'node_count',
      } satisfies Partial<AtifTooLargeError>);

      let postedMaxNodes: number | undefined;
      class NodeCapWorker {
        onmessage: ((e: MessageEvent) => void) | null = null;
        onerror: ((e: ErrorEvent) => void) | null = null;
        postMessage(req: { maxNodes?: number }): void {
          postedMaxNodes = req.maxNodes;
          queueMicrotask(() => {
            this.onmessage?.({
              data: {
                ok: false,
                tooLargeReason: 'node_count',
                message: 'ATIF trajectory exceeds the browser viewer limit of 100 JSON nodes',
              },
            } as MessageEvent);
          });
        }
        terminate(): void {}
      }
      vi.stubGlobal('Worker', NodeCapWorker);

      await expect(decodeAtifPayload(raw, 'identity', { maxNodes: 100 })).rejects.toMatchObject({
        name: 'AtifTooLargeError',
        reason: 'node_count',
      } satisfies Partial<AtifTooLargeError>);
      expect(postedMaxNodes).toBe(100);
    });

    it('enforces maxDepth on in-process decode and propagates nesting_depth from Web Worker', async () => {
      const deep = `${'{"n":'.repeat(3_000)}1${'}'.repeat(3_000)}`;
      const raw = new TextEncoder().encode(
        `{"schema_version":"ATIF-v1.8","steps":[{"step_id":1,"source":"agent","extra":${deep}}]}`
      );
      await expect(decodeAtifPayload(raw, 'identity')).rejects.toMatchObject({
        name: 'AtifTooLargeError',
        reason: 'nesting_depth',
      } satisfies Partial<AtifTooLargeError>);

      // Exact maxDepth succeeds in-process (root=1, steps=2, step=3, extra=4, 10 nested objects = 14)
      const exactDepth = 14;
      const exactExtra = `${'{"n":'.repeat(exactDepth - 4)}1${'}'.repeat(exactDepth - 4)}`;
      const exactRaw = new TextEncoder().encode(
        `{"schema_version":"ATIF-v1.8","steps":[{"step_id":1,"source":"agent","extra":{"k":${exactExtra}}}]}`
      );
      const ok = await decodeAtifPayload(exactRaw, 'identity', { maxDepth: exactDepth });
      expect(ok.steps).toHaveLength(1);

      let postedMaxDepth: number | undefined;
      class DepthCapWorker {
        onmessage: ((e: MessageEvent) => void) | null = null;
        onerror: ((e: ErrorEvent) => void) | null = null;
        postMessage(req: { maxDepth?: number }): void {
          postedMaxDepth = req.maxDepth;
          queueMicrotask(() => {
            this.onmessage?.({
              data: {
                ok: false,
                tooLargeReason: 'nesting_depth',
                message:
                  'ATIF trajectory exceeds the browser viewer nesting depth limit of 64 levels',
              },
            } as MessageEvent);
          });
        }
        terminate(): void {}
      }
      vi.stubGlobal('Worker', DepthCapWorker);

      await expect(decodeAtifPayload(raw, 'identity', { maxDepth: 64 })).rejects.toMatchObject({
        name: 'AtifTooLargeError',
        reason: 'nesting_depth',
      } satisfies Partial<AtifTooLargeError>);
      expect(postedMaxDepth).toBe(64);
    });

    it('rejects invalid JSON or payloads missing steps', async () => {
      const badJson = new TextEncoder().encode('{not-json');
      await expect(decodeAtifPayload(badJson, 'identity')).rejects.toThrow(/Failed to parse ATIF/);

      const missingSteps = new TextEncoder().encode(
        JSON.stringify({ schema_version: 'ATIF-v1.8' })
      );
      await expect(decodeAtifPayload(missingSteps, 'identity')).rejects.toThrow(
        /missing a steps array/
      );
    });

    it('fetches signed URL with credentials omitted and decodes gzip body', async () => {
      const traj = makeSampleTrajectory(2);
      const gz = gzipSync(Buffer.from(JSON.stringify(traj), 'utf-8'));
      fetchMock.mockResolvedValueOnce(
        new Response(gz, { status: 200, headers: { 'Content-Type': 'application/gzip' } })
      );

      const result = await fetchAndDecodeAtifFromSignedUrl({
        agent_id: 'agent-1',
        run_id: 'run-1',
        session_id: 'sess-1',
        parser_version: 'p1',
        inventory_seq: 1,
        atif_schema_version: 'ATIF-v1.8',
        file_format: 'json',
        content_encoding: 'gzip',
        url: 'https://storage.example/signed-atif?sig=xyz',
        method: 'GET',
        expires_at: '2026-12-01T02:00:00Z',
        content_type: 'application/gzip',
      });

      expect(result.steps).toHaveLength(2);
      expect(fetchMock).toHaveBeenCalledWith(
        'https://storage.example/signed-atif?sig=xyz',
        expect.objectContaining({ method: 'GET', credentials: 'omit' })
      );
    });

    it('refuses unsafe signed URLs before calling fetch', async () => {
      await expect(
        fetchAndDecodeAtifFromSignedUrl({
          agent_id: 'agent-1',
          run_id: 'run-1',
          session_id: 'sess-1',
          parser_version: 'p1',
          inventory_seq: 1,
          atif_schema_version: 'ATIF-v1.8',
          file_format: 'json',
          content_encoding: 'identity',
          url: 'javascript:alert(1)',
          method: 'GET',
          expires_at: '2026-12-01T02:00:00Z',
          content_type: 'application/json',
        })
      ).rejects.toThrow(/valid signed URL/);
      expect(fetchMock).not.toHaveBeenCalled();
    });
  });

  describe('formatting, safety, subagent resolution, and pagination helpers', () => {
    it('builds sanitized download filenames', () => {
      expect(
        buildAtifDownloadFilename('sess-01', { content_encoding: 'gzip', file_format: 'json' })
      ).toBe('sess-01.atif.json.gz');
      expect(
        buildAtifDownloadFilename('sess-02', { content_encoding: 'gzip', file_format: 'jsonl' })
      ).toBe('sess-02.atif.jsonl.gz');
      expect(
        buildAtifDownloadFilename('sess-02', { content_encoding: 'identity', file_format: 'jsonl' })
      ).toBe('sess-02.atif.jsonl');
      expect(
        buildAtifDownloadFilename('sess-03', {
          content_encoding: 'gzip',
          file_format: '../evil/ext',
        })
      ).toBe('sess-03.atif.json.gz');
      expect(
        buildAtifDownloadFilename('../evil/path?x=1', {
          content_encoding: 'identity',
          file_format: 'json',
        })
      ).toBe('.._evil_path_x_1.atif.json');
    });

    it('extracts schema-unknown fields cleanly', () => {
      const step: AtifStep = {
        step_id: 1,
        source: 'agent',
        message: 'hi',
        future_field: { nested: true },
        another_v2_flag: 42,
      };
      const unknown = extractUnknownFields(step, ATIF_STEP_KNOWN_KEYS);
      expect(unknown).toEqual({ future_field: { nested: true }, another_v2_flag: 42 });

      const cleanStep: AtifStep = { step_id: 1, source: 'user', message: 'hello' };
      expect(extractUnknownFields(cleanStep, ATIF_STEP_KNOWN_KEYS)).toBeNull();
    });

    it('truncates long strings and JSON safely', () => {
      const short = truncateText('hello', 10);
      expect(short).toEqual({ text: 'hello', truncated: false, totalChars: 5 });

      const long = truncateText('a'.repeat(50), 10);
      expect(long.truncated).toBe(true);
      expect(long.totalChars).toBe(50);
      expect(long.text).toBe('aaaaaaaaaa…');

      const pretty = safeJsonPretty({ a: 'x'.repeat(100) }, 20);
      expect(pretty.truncated).toBe(true);
    });

    it('formats USD costs accurately', () => {
      expect(formatAtifCost(null)).toBeNull();
      expect(formatAtifCost(undefined)).toBeNull();
      expect(formatAtifCost(0)).toBe('$0.00');
      expect(formatAtifCost(0.0042)).toBe('$0.0042');
      expect(formatAtifCost(1.234)).toBe('$1.23');
    });

    it('resolves embedded subagents strictly by trajectory_id', () => {
      const subTraj: AtifTrajectory = {
        ...makeSampleTrajectory(1),
        trajectory_id: 'traj-sub-1',
        session_id: 'shared-sess',
      };
      const root: AtifTrajectory = {
        ...makeSampleTrajectory(1),
        session_id: 'shared-sess',
        subagent_trajectories: [subTraj],
      };

      expect(resolveEmbeddedSubagent(root, { trajectory_id: 'traj-sub-1' })).toBe(subTraj);
      // session_id alone is informational only per ATIF-v1.8 schema
      expect(resolveEmbeddedSubagent(root, { session_id: 'shared-sess' })).toBeNull();
      expect(resolveEmbeddedSubagent(root, { trajectory_id: 'missing' })).toBeNull();
    });

    it('filters and paginates 12,000 steps into bounded slices', () => {
      const steps: AtifStep[] = Array.from({ length: 12_000 }, (_, i) => ({
        step_id: i + 1,
        source: i % 3 === 0 ? 'user' : i % 3 === 1 ? 'agent' : 'system',
        message: `msg ${i + 1}`,
      }));

      const agentOnly = filterAtifSteps(steps, 'agent');
      expect(agentOnly).toHaveLength(4_000);

      const page1 = paginateAtifSteps(steps, 1, 50);
      expect(page1.items).toHaveLength(50);
      expect(page1.totalPages).toBe(240);
      expect(page1.startIndex).toBe(0);
      expect(page1.endIndex).toBe(50);

      const lastPage = paginateAtifSteps(steps, 999, 50);
      expect(lastPage.page).toBe(240);
      expect(lastPage.items).toHaveLength(50);
      expect(lastPage.items[49].step_id).toBe(12_000);
    });
  });
});
