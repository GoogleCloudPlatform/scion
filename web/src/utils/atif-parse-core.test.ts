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
  MAX_ATIF_JSON_DEPTH,
  MAX_ATIF_JSON_NODES,
  countJsonNodesBounded,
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
    });
  });
});
