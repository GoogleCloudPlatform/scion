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
import { describe, it, expect } from 'vitest';
import {
  AtifTooLargeError,
  EVENT_MODE_UNSUPPORTED_ERROR,
  MAX_ATIF_JSON_DEPTH,
  MAX_ATIF_JSON_NODES,
  MAX_ATIF_NDJSON_LINE_BYTES,
  countJsonNodesBounded,
  detectAtifFormat,
  gunzipBytes,
  isGzipBytes,
  parseAndValidateAtifPayload,
} from './atif-parse-core.js';

describe('atif-parse-core (shared worker-safe ATIF parse helper)', () => {
  describe('isGzipBytes', () => {
    it('detects RFC 1952 gzip magic bytes', () => {
      expect(isGzipBytes(new Uint8Array([0x1f, 0x8b, 0x08]))).toBe(true);
      expect(isGzipBytes(new Uint8Array([0x1f, 0x8b]))).toBe(true);
      expect(isGzipBytes(new Uint8Array([0x1f]))).toBe(false);
      expect(isGzipBytes(new Uint8Array([]))).toBe(false);
      expect(isGzipBytes(new TextEncoder().encode('{"steps":[]}'))).toBe(false);
    });
  });

  describe('gunzipBytes', () => {
    it('decompresses valid gzip payloads within maxBytes', async () => {
      const payload = '{"steps":[]}';
      const gz = new Uint8Array(gzipSync(Buffer.from(payload, 'utf-8')));
      const out = await gunzipBytes(gz, 1024);
      expect(new TextDecoder().decode(out)).toBe(payload);
    });

    it('rejects gzip payloads whose decompressed output exceeds maxBytes', async () => {
      const gz = new Uint8Array(gzipSync(Buffer.from('a'.repeat(4096), 'utf-8')));
      await expect(gunzipBytes(gz, 128)).rejects.toMatchObject({
        name: 'AtifTooLargeError',
        reason: 'decompressed_size',
      } satisfies Partial<AtifTooLargeError>);
    });
  });

  describe('countJsonNodesBounded', () => {
    it('counts primitives, arrays, and nested objects accurately', () => {
      expect(countJsonNodesBounded(null, 10)).toBe(1);
      expect(countJsonNodesBounded(42, 10)).toBe(1);
      expect(countJsonNodesBounded({}, 10)).toBe(1);
      expect(countJsonNodesBounded([], 10)).toBe(1);
      // root (1) + 1 (2) + array (3) + 2 (4) + obj (5) + 3 (6) = 6
      expect(countJsonNodesBounded({ a: 1, b: [2, { c: 3 }] }, 10)).toBe(6);
      // Exact boundary succeeds (ending on primitive and ending on container)
      expect(countJsonNodesBounded({ a: 1, b: [2, { c: 3 }] }, 6)).toBe(6);
      expect(countJsonNodesBounded({}, 1)).toBe(1);
      expect(countJsonNodesBounded({ a: {} }, 2)).toBe(2);
    });

    it('throws AtifTooLargeError(node_count) when node count exceeds maxNodes', () => {
      expect(() => countJsonNodesBounded({ a: 1, b: [2, { c: 3 }] }, 5)).toThrow(AtifTooLargeError);
      try {
        countJsonNodesBounded({ a: 1, b: [2, { c: 3 }] }, 5);
      } catch (err) {
        expect(err).toBeInstanceOf(AtifTooLargeError);
        expect((err as AtifTooLargeError).reason).toBe('node_count');
        expect((err as AtifTooLargeError).message).toMatch(/5 JSON nodes/);
      }
    });

    it('fails fast on wide arrays and wide objects without exceeding cap', () => {
      const wideArray = new Array<number>(10_000).fill(0);
      expect(() => countJsonNodesBounded(wideArray, 500)).toThrow(AtifTooLargeError);

      const wideObj: Record<string, number> = {};
      for (let i = 0; i < 1_000; i++) {
        wideObj[`k${i}`] = i;
      }
      expect(() => countJsonNodesBounded(wideObj, 500)).toThrow(AtifTooLargeError);
    });

    it('enforces maxDepth on nested objects and arrays, accepting exact maxDepth', () => {
      // Depth 1: root container with primitive child
      expect(countJsonNodesBounded({ a: 1 }, 10, 1)).toBe(2);
      expect(countJsonNodesBounded([1, 2], 10, 1)).toBe(3);

      // Depth 2: nested object or array
      expect(countJsonNodesBounded({ a: {} }, 10, 2)).toBe(2);
      expect(countJsonNodesBounded([[]], 10, 2)).toBe(2);

      // Exceeding maxDepth throws AtifTooLargeError('nesting_depth')
      try {
        countJsonNodesBounded({ a: {} }, 10, 1);
        expect.unreachable('expected AtifTooLargeError');
      } catch (err) {
        expect(err).toBeInstanceOf(AtifTooLargeError);
        expect((err as AtifTooLargeError).reason).toBe('nesting_depth');
        expect((err as AtifTooLargeError).message).toMatch(/1 levels/);
      }

      expect(() => countJsonNodesBounded([[]], 10, 1)).toThrow(AtifTooLargeError);
      expect(() => countJsonNodesBounded({}, 10, 0)).toThrow(AtifTooLargeError);
      // Primitives have container depth 0
      expect(countJsonNodesBounded(42, 10, 0)).toBe(1);
    });

    it('rejects deeply nested payloads under default maxDepth without stack overflow', () => {
      // 3,000 levels of nesting (~6 KB JSON) stays well under maxNodes (1.5M)
      // but would overflow Chromium structured clone / postMessage without a depth cap.
      let node: Record<string, unknown> = { leaf: 1 };
      for (let i = 0; i < 3_000; i++) {
        node = { n: node };
      }
      try {
        countJsonNodesBounded(node);
        expect.unreachable('expected AtifTooLargeError');
      } catch (err) {
        expect(err).toBeInstanceOf(AtifTooLargeError);
        expect((err as AtifTooLargeError).reason).toBe('nesting_depth');
      }
    });

    it('traverses deeply nested objects iteratively without stack overflow when maxDepth is raised', () => {
      // 10,000 levels of nesting would overflow a naive recursive traversal in V8.
      // Default MAX_ATIF_JSON_DEPTH rejects this shape; raising maxDepth verifies
      // the explicit-stack traversal itself does not overflow the JS call stack.
      const depth = 10_000;
      let node: Record<string, unknown> = { leaf: 1 };
      for (let i = 0; i < depth; i++) {
        node = { n: node };
      }
      // depth + 1 nested objects (depth = depth + 1) + 1 leaf primitive = depth + 2 nodes
      expect(countJsonNodesBounded(node, depth + 2, depth + 1)).toBe(depth + 2);
      expect(() => countJsonNodesBounded(node, depth + 1, depth + 1)).toThrow(AtifTooLargeError);
      expect(() => countJsonNodesBounded(node, depth + 2, depth)).toThrow(AtifTooLargeError);
    });
  });

  describe('parseAndValidateAtifPayload', () => {
    it('parses valid gzipped and uncompressed ATIF payloads', async () => {
      const payload = JSON.stringify({
        schema_version: 'ATIF-v1.8',
        session_id: 'sess-core',
        steps: [{ step_id: 1, source: 'user', message: 'hi' }],
      });
      const gz = new Uint8Array(gzipSync(Buffer.from(payload, 'utf-8')));
      const fromGz = await parseAndValidateAtifPayload(gz, { contentEncoding: 'gzip' });
      expect(fromGz.steps).toHaveLength(1);

      const raw = new TextEncoder().encode(payload);
      const fromRaw = await parseAndValidateAtifPayload(raw, { contentEncoding: 'identity' });
      expect(fromRaw.steps).toHaveLength(1);
    });

    it('rejects empty gzip payloads, invalid JSON, non-objects, and missing steps', async () => {
      await expect(
        parseAndValidateAtifPayload(new Uint8Array(0), { contentEncoding: 'gzip' })
      ).rejects.toThrow(/empty/);

      await expect(
        parseAndValidateAtifPayload(new TextEncoder().encode('{bad-json'))
      ).rejects.toThrow(/Failed to parse ATIF JSON/);

      await expect(parseAndValidateAtifPayload(new TextEncoder().encode('[]'))).rejects.toThrow(
        /must be a JSON object/
      );

      await expect(parseAndValidateAtifPayload(new TextEncoder().encode('{}'))).rejects.toThrow(
        /missing a steps array/
      );
    });

    it('enforces maxDecompressedBytes on uncompressed payloads and maxSteps', async () => {
      const raw = new TextEncoder().encode(
        JSON.stringify({ steps: [{ step_id: 1 }, { step_id: 2 }, { step_id: 3 }] })
      );

      await expect(
        parseAndValidateAtifPayload(raw, { maxDecompressedBytes: 16 })
      ).rejects.toMatchObject({
        name: 'AtifTooLargeError',
        reason: 'decompressed_size',
      } satisfies Partial<AtifTooLargeError>);

      await expect(parseAndValidateAtifPayload(raw, { maxSteps: 2 })).rejects.toMatchObject({
        name: 'AtifTooLargeError',
        reason: 'step_count',
      } satisfies Partial<AtifTooLargeError>);
    });

    it('rejects a small gzip payload with a huge nested extra tree via node_count cap', async () => {
      // Single step (well under maxSteps) with 5,000 nested objects inside `extra`.
      const extraItems = new Array<string>(5_000).fill('{"a":1,"b":2}').join(',');
      const json = `{"schema_version":"ATIF-v1.8","steps":[{"step_id":1,"source":"agent","extra":{"blob":[${extraItems}]}}]}`;
      const gz = new Uint8Array(gzipSync(Buffer.from(json, 'utf-8')));
      expect(gz.byteLength).toBeLessThan(1024);

      await expect(
        parseAndValidateAtifPayload(gz, { contentEncoding: 'gzip', maxNodes: 2_000 })
      ).rejects.toMatchObject({
        name: 'AtifTooLargeError',
        reason: 'node_count',
      } satisfies Partial<AtifTooLargeError>);
    });

    it('rejects a small deeply nested payload under maxNodes via nesting_depth cap and accepts exact maxDepth', async () => {
      // Build 3,000 levels inside steps[0].extra (~18 KB JSON, ~3,008 nodes — well under maxNodes).
      const deep = `${'{"n":'.repeat(3_000)}1${'}'.repeat(3_000)}`;
      const deepJson = `{"schema_version":"ATIF-v1.8","steps":[{"step_id":1,"source":"agent","extra":${deep}}]}`;
      const deepBytes = new TextEncoder().encode(deepJson);

      await expect(parseAndValidateAtifPayload(deepBytes)).rejects.toMatchObject({
        name: 'AtifTooLargeError',
        reason: 'nesting_depth',
      } satisfies Partial<AtifTooLargeError>);

      // Exact boundary: root (1) -> steps (2) -> step[0] (3) -> extra (4) -> (maxDepth - 4) more containers
      const maxDepth = 32;
      const nestedInsideExtra = maxDepth - 4;
      const exactExtra = `${'{"n":'.repeat(nestedInsideExtra)}1${'}'.repeat(nestedInsideExtra)}`;
      const exactJson = `{"schema_version":"ATIF-v1.8","steps":[{"step_id":1,"source":"agent","extra":{"k":${exactExtra}}}]}`;
      // Note: extra itself is depth 4, so {"k":...} at depth 4 + nestedInsideExtra wrappers = maxDepth total.
      const exactBytes = new TextEncoder().encode(exactJson);
      const parsed = await parseAndValidateAtifPayload(exactBytes, { maxDepth });
      expect(parsed.steps).toHaveLength(1);

      // One level deeper than maxDepth is rejected.
      const overExtra = `${'{"n":'.repeat(nestedInsideExtra + 1)}1${'}'.repeat(nestedInsideExtra + 1)}`;
      const overJson = `{"schema_version":"ATIF-v1.8","steps":[{"step_id":1,"source":"agent","extra":{"k":${overExtra}}}]}`;
      await expect(
        parseAndValidateAtifPayload(new TextEncoder().encode(overJson), { maxDepth })
      ).rejects.toMatchObject({
        name: 'AtifTooLargeError',
        reason: 'nesting_depth',
      } satisfies Partial<AtifTooLargeError>);
    });

    it('exports default MAX_ATIF_JSON_NODES and MAX_ATIF_JSON_DEPTH caps in safe ranges', () => {
      expect(MAX_ATIF_JSON_NODES).toBeGreaterThanOrEqual(1_000_000);
      expect(MAX_ATIF_JSON_NODES).toBeLessThanOrEqual(2_000_000);
      expect(MAX_ATIF_JSON_DEPTH).toBeGreaterThanOrEqual(128);
      expect(MAX_ATIF_JSON_DEPTH).toBeLessThanOrEqual(1_000);
      expect(MAX_ATIF_NDJSON_LINE_BYTES).toBe(16 * 1024 * 1024);
    });
  });

  describe('ATIF v2.0 4-step format detection and NDJSON parsing', () => {
    it('implements ATIF 4-step format detection across v1.8 and v2.0 inputs', () => {
      // Step 1: type == "meta" -> trajectories vs events
      expect(
        detectAtifFormat(
          '{"type":"meta","meta":{"schema_version":"ATIF-v2.0","document_type":"trajectories"}}\n'
        )
      ).toBe('v2_trajectories');
      expect(
        detectAtifFormat(
          '\n  {"type":"meta","meta":{"schema_version":"ATIF-v2.0","document_type":"events"}}\n'
        )
      ).toBe('v2_events');

      // Step 2: minified ATIF-v1.x JSON
      expect(detectAtifFormat('{"schema_version":"ATIF-v1.8","steps":[]}')).toBe('v1_json');

      // Step 3: headerless event stream (type == "event")
      expect(
        detectAtifFormat(
          '{"type":"event","event":{"event_id":"e1","timestamp":"2026-01-01T00:00:00Z"}}\n'
        )
      ).toBe('v2_events');

      // Step 4: pretty-printed v1.x JSON
      expect(detectAtifFormat('{\n  "schema_version": "ATIF-v1.8",\n  "steps": []\n}')).toBe(
        'v1_json'
      );
    });

    it('parses gzipped and plain ATIF-v2.0 NDJSON with content, actions, compaction, metrics, and attribution', async () => {
      const lines = [
        JSON.stringify({
          type: 'meta',
          meta: { schema_version: 'ATIF-v2.0', document_type: 'trajectories' },
        }),
        JSON.stringify({
          type: 'session',
          session_id: 'sess-v2',
          session: { title: 'V2 Session' },
        }),
        JSON.stringify({
          type: 'trajectory',
          session_id: 'sess-v2',
          trajectory_id: 'traj-main',
          trajectory: {
            agent: {
              name: 'claude-code',
              version: '2.1.50',
              model: { name: 'claude-sonnet-4-5' },
            },
            final_metrics: {
              total_steps: 2,
              total_input_tokens: 1200,
              total_cache_read_tokens: 400,
              total_cache_write_tokens: 150,
              total_output_tokens: 300,
              total_reasoning_tokens: 80,
              total_cost_usd: 0.042,
            },
            extensions: {
              'io.scion.trajectory': {
                run_id: 'run-v2',
                parser_version: 'claude-2',
                template: 'developer',
              },
            },
          },
        }),
        // Unknown record type should be skipped (forward-compat)
        JSON.stringify({ type: 'future_record_v21', payload: { ok: true } }),
        JSON.stringify({
          type: 'step',
          session_id: 'sess-v2',
          trajectory_id: 'traj-main',
          step: {
            step_id: 1,
            source: 'user',
            start_time: '2026-12-01T00:00:01Z',
            content: [{ type: 'text', text: 'Run tests' }],
          },
        }),
        JSON.stringify({
          type: 'step',
          session_id: 'sess-v2',
          trajectory_id: 'traj-main',
          step: {
            step_id: 2,
            source: 'agent',
            start_time: '2026-12-01T00:00:02Z',
            model: { name: 'claude-sonnet-4-5' },
            compaction: {
              trigger: 'auto',
              tokens_before: 100000,
              tokens_after: 20000,
              summary: 'Compacted earlier turns',
            },
            content: [
              { type: 'reasoning', reasoning: { text: 'Thinking step', summarized: false } },
              { type: 'text', text: 'Running vitest.' },
              { type: 'action', action_id: 'act-1' },
            ],
            actions: [
              {
                action_id: 'act-1',
                name: 'run_shell',
                executor: 'environment',
                arguments: { cmd: 'npm test' },
                errored: true,
                error: { code: 'EXIT_1', message: '1 test failed' },
                output: [{ type: 'text', text: 'FAIL src/foo.test.ts' }],
              },
            ],
            metrics: {
              input_tokens: 1200,
              cache_read_tokens: 400,
              cache_write_tokens: 150,
              output_tokens: 300,
              reasoning_tokens: 80,
              cost_usd: 0.042,
            },
          },
        }),
      ].join('\n');

      const gz = new Uint8Array(gzipSync(Buffer.from(lines, 'utf-8')));
      const parsed = await parseAndValidateAtifPayload(gz, { contentEncoding: 'gzip' });

      expect(parsed.schemaVersion).toBe('ATIF-v2.0');
      expect(parsed.fileFormat).toBe('jsonl');
      expect(parsed.sessionId).toBe('sess-v2');
      expect(parsed.trajectoryId).toBe('traj-main');
      expect(parsed.agent.name).toBe('claude-code');
      expect(parsed.agent.model_name).toBe('claude-sonnet-4-5');
      expect(parsed.scionAttribution).toEqual({
        run_id: 'run-v2',
        parser_version: 'claude-2',
        template: 'developer',
      });
      expect(parsed.finalMetrics?.total_cache_write_tokens).toBe(150);
      expect(parsed.finalMetrics?.total_reasoning_tokens).toBe(80);
      expect(parsed.steps).toHaveLength(2);
      expect(parsed.steps[1].compaction?.trigger).toBe('auto');
      expect(parsed.steps[1].actions?.[0].errored).toBe(true);
      expect(parsed.steps[1].actions?.[0].error?.code).toBe('EXIT_1');
      expect(parsed.steps[1].metrics?.cacheWriteTokens).toBe(150);
      expect(parsed.steps[1].metrics?.reasoningTokens).toBe(80);
    });

    it('supports multi-trajectory ATIF-v2.0 files and selects trunk trajectory by default', async () => {
      const lines = [
        JSON.stringify({
          type: 'meta',
          meta: { schema_version: 'ATIF-v2.0', document_type: 'trajectories' },
        }),
        JSON.stringify({
          type: 'trajectory',
          session_id: 'sess-multi',
          trajectory_id: 'traj-branch',
          trajectory: {
            parent_trajectory_id: 'traj-root',
            parent_reason: 'subagent',
            agent: { name: 'sub-agent' },
          },
        }),
        JSON.stringify({
          type: 'step',
          session_id: 'sess-multi',
          trajectory_id: 'traj-branch',
          step: { step_id: 1, source: 'agent', content: [{ type: 'text', text: 'branch step' }] },
        }),
        JSON.stringify({
          type: 'trajectory',
          session_id: 'sess-multi',
          trajectory_id: 'traj-root',
          trajectory: {
            agent: { name: 'root-agent' },
          },
        }),
        JSON.stringify({
          type: 'step',
          session_id: 'sess-multi',
          trajectory_id: 'traj-root',
          step: { step_id: 1, source: 'user', content: [{ type: 'text', text: 'root step' }] },
        }),
      ].join('\n');

      const parsed = await parseAndValidateAtifPayload(new TextEncoder().encode(lines));
      expect(parsed.trajectoryId).toBe('traj-root');
      expect(parsed.trajectories).toHaveLength(2);
      expect(parsed.trajectories?.map((t) => t.trajectoryId)).toEqual(['traj-branch', 'traj-root']);
    });

    it('rejects event-mode .atif-e.jsonl streams (with meta header or headerless)', async () => {
      const withMeta = [
        JSON.stringify({
          type: 'meta',
          meta: { schema_version: 'ATIF-v2.0', document_type: 'events' },
        }),
        JSON.stringify({
          type: 'event',
          event: { event_id: 'e1', timestamp: '2026-12-01T00:00:00Z' },
        }),
      ].join('\n');

      await expect(parseAndValidateAtifPayload(new TextEncoder().encode(withMeta))).rejects.toThrow(
        EVENT_MODE_UNSUPPORTED_ERROR
      );

      const headerless = JSON.stringify({
        type: 'event',
        event: { event_id: 'e1', timestamp: '2026-12-01T00:00:00Z' },
      });
      await expect(
        parseAndValidateAtifPayload(new TextEncoder().encode(headerless))
      ).rejects.toThrow(EVENT_MODE_UNSUPPORTED_ERROR);
    });

    it('enforces line_size, cumulative step_count, cumulative node_count, and nesting_depth on NDJSON', async () => {
      const meta = JSON.stringify({
        type: 'meta',
        meta: { schema_version: 'ATIF-v2.0', document_type: 'trajectories' },
      });
      const traj = JSON.stringify({
        type: 'trajectory',
        trajectory_id: 't1',
        trajectory: { agent: { name: 'a' } },
      });

      // line_size cap
      const bigLine = JSON.stringify({
        type: 'step',
        trajectory_id: 't1',
        step: { step_id: 1, source: 'user', content: [{ type: 'text', text: 'x'.repeat(200) }] },
      });
      await expect(
        parseAndValidateAtifPayload(new TextEncoder().encode(`${meta}\n${traj}\n${bigLine}`), {
          maxLineBytes: 128,
        })
      ).rejects.toMatchObject({
        name: 'AtifTooLargeError',
        reason: 'line_size',
      } satisfies Partial<AtifTooLargeError>);

      // cumulative step_count cap
      const stepLines = [1, 2, 3].map((id) =>
        JSON.stringify({
          type: 'step',
          trajectory_id: 't1',
          step: { step_id: id, source: 'user' },
        })
      );
      await expect(
        parseAndValidateAtifPayload(
          new TextEncoder().encode([meta, traj, ...stepLines].join('\n')),
          { maxSteps: 2 }
        )
      ).rejects.toMatchObject({
        name: 'AtifTooLargeError',
        reason: 'step_count',
      } satisfies Partial<AtifTooLargeError>);

      // cumulative node_count cap across lines
      await expect(
        parseAndValidateAtifPayload(
          new TextEncoder().encode([meta, traj, ...stepLines].join('\n')),
          { maxNodes: 15 }
        )
      ).rejects.toMatchObject({
        name: 'AtifTooLargeError',
        reason: 'node_count',
      } satisfies Partial<AtifTooLargeError>);

      // nesting_depth cap on NDJSON line
      const deep = `${'{"n":'.repeat(600)}1${'}'.repeat(600)}`;
      const deepStep = `{"type":"step","trajectory_id":"t1","step":{"step_id":1,"source":"agent","extensions":{"com.test.deep":${deep}}}}`;
      await expect(
        parseAndValidateAtifPayload(new TextEncoder().encode(`${meta}\n${traj}\n${deepStep}`))
      ).rejects.toMatchObject({
        name: 'AtifTooLargeError',
        reason: 'nesting_depth',
      } satisfies Partial<AtifTooLargeError>);
    });
  });
});
