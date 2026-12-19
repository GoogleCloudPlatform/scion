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
 * Worker-safe, DOM-free ATIF payload decompression, 4-step format detection,
 * v1.8 JSON / v2.0 NDJSON parsing, structural/resource-bound validation, and
 * normalization into `NormalizedAtifTrajectory` shared by both the Web Worker
 * (`atif-parse-worker.ts`) and the in-process fallback (`trajectory-atif.ts`).
 */

import {
  ATIF_STEP_KNOWN_KEYS,
  ATIF_TRAJECTORY_KNOWN_KEYS,
  ATIF_V2_STEP_KNOWN_KEYS,
  ATIF_V2_TRAJECTORY_KNOWN_KEYS,
  type AtifContentPart,
  type AtifMessageContent,
  type AtifStep,
  type AtifTrajectory,
  type AtifV2Action,
  type AtifV2ContentPart,
  type AtifV2DocumentMeta,
  type AtifV2Extensions,
  type AtifV2FinalMetrics,
  type AtifV2Session,
  type AtifV2Step,
  type AtifV2Trajectory,
  type NormalizedAtifAction,
  type NormalizedAtifContentBlock,
  type NormalizedAtifFinalMetrics,
  type NormalizedAtifStep,
  type NormalizedAtifStepMetrics,
  type NormalizedAtifTrajectory,
} from '../shared/atif-types.js';

/** Maximum decompressed ATIF payload size accepted in-browser (32 MiB). */
export const MAX_ATIF_DECOMPRESSED_BYTES = 32 * 1024 * 1024;

/** Maximum single NDJSON line byte length accepted in-browser (16 MiB). */
export const MAX_ATIF_NDJSON_LINE_BYTES = 16 * 1024 * 1024;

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

export const EVENT_MODE_UNSUPPORTED_ERROR =
  'Event-mode `.atif-e.jsonl` streams are not yet supported in the browser viewer; export the file locally';

export type AtifTooLargeReason =
  | 'compressed_size'
  | 'decompressed_size'
  | 'line_size'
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
  maxLineBytes?: number | undefined;
  maxSteps?: number | undefined;
  maxNodes?: number | undefined;
  maxDepth?: number | undefined;
}

export type DetectedAtifFormat = 'v1_json' | 'v2_trajectories' | 'v2_events';

const intFormatter = new Intl.NumberFormat('en-US');
const textEncoder = new TextEncoder();

function formatCount(value: number): string {
  return intFormatter.format(value);
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function extractUnknownKeys(
  obj: Record<string, unknown> | null | undefined,
  knownKeys: ReadonlySet<string>
): Record<string, unknown> | null {
  if (!isPlainObject(obj)) return null;
  let result: Record<string, unknown> | null = null;
  for (const key of Object.keys(obj)) {
    if (!knownKeys.has(key)) {
      if (!result) result = {};
      result[key] = obj[key];
    }
  }
  return result;
}

function utf8ByteLength(str: string): number {
  // Fast path: pure ASCII strings have byteLength === length.
  // Only allocate via TextEncoder when length could exceed a cap or contains non-ASCII.
  let nonAscii = false;
  for (let i = 0; i < str.length; i++) {
    if (str.charCodeAt(i) >= 0x80) {
      nonAscii = true;
      break;
    }
  }
  return nonAscii ? textEncoder.encode(str).byteLength : str.length;
}

function findExtensionCaseInsensitive(
  extensions: AtifV2Extensions | null | undefined,
  namespace: string
): Record<string, unknown> | null {
  if (!isPlainObject(extensions)) return null;
  const exact = extensions[namespace];
  if (isPlainObject(exact)) return exact;
  const target = namespace.toLowerCase();
  for (const key of Object.keys(extensions)) {
    if (key.toLowerCase() === target && isPlainObject(extensions[key])) {
      return extensions[key];
    }
  }
  return null;
}

function findScionExtraV18(
  extra: Record<string, unknown> | null | undefined
): Record<string, unknown> | null {
  if (!isPlainObject(extra)) return null;
  const exact = extra.scion;
  if (isPlainObject(exact)) return exact;
  for (const key of Object.keys(extra)) {
    const val = extra[key];
    if (key.toLowerCase() === 'scion' && isPlainObject(val)) {
      return val;
    }
  }
  return null;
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
 * Implements ATIF's 4-step normative format detection on decoded UTF-8 text:
 * 1. First non-empty line is a JSON object with `type == "meta"` -> ATIF v2.0
 *    NDJSON (inspect `meta.document_type`: `"trajectories"` vs `"events"`).
 * 2. First non-empty line is a JSON object with `schema_version` starting with
 *    `"ATIF-v1"` -> ATIF v1.x JSON (minified).
 * 3. First non-empty line is a JSON object with `type == "event"` -> headerless
 *    ATIF v2.0 event stream.
 * 4. Otherwise -> ATIF v1.x JSON (pretty-printed single JSON document).
 */
export function detectAtifFormat(text: string): DetectedAtifFormat {
  let pos = 0;
  const len = text.length;
  let firstLine = '';
  while (pos < len) {
    const nl = text.indexOf('\n', pos);
    const end = nl === -1 ? len : nl;
    const rawLine = text.slice(pos, end).trim();
    pos = nl === -1 ? len : nl + 1;
    if (rawLine.length > 0) {
      firstLine = rawLine;
      break;
    }
  }

  if (!firstLine) {
    return 'v1_json';
  }

  let parsedFirst: unknown;
  try {
    parsedFirst = JSON.parse(firstLine);
  } catch {
    // Step 4: pretty-printed JSON (e.g. "{" alone on line 1) or invalid JSON
    return 'v1_json';
  }

  if (isPlainObject(parsedFirst)) {
    // Step 1: type == "meta"
    if (parsedFirst.type === 'meta') {
      const meta = isPlainObject(parsedFirst.meta) ? parsedFirst.meta : null;
      const docType = typeof meta?.document_type === 'string' ? meta.document_type : '';
      if (docType === 'events') {
        return 'v2_events';
      }
      if (docType === 'trajectories') {
        return 'v2_trajectories';
      }
      throw new Error(
        `Unsupported ATIF v2 document_type ${JSON.stringify(docType || '(missing)')}`
      );
    }

    // Step 2: schema_version starting with "ATIF-v1"
    if (
      typeof parsedFirst.schema_version === 'string' &&
      parsedFirst.schema_version.startsWith('ATIF-v1')
    ) {
      return 'v1_json';
    }

    // Step 3: headerless event stream (type == "event")
    if (parsedFirst.type === 'event') {
      return 'v2_events';
    }
  }

  // Step 4: fallback to v1 JSON
  return 'v1_json';
}

// ---------------------------------------------------------------------------
// Normalization: ATIF-v1.8 -> NormalizedAtifTrajectory
// ---------------------------------------------------------------------------

function normalizeV18Content(content: AtifMessageContent): NormalizedAtifContentBlock[] {
  if (typeof content === 'string') {
    return content === '' ? [] : [{ kind: 'text', text: content }];
  }
  if (Array.isArray(content)) {
    return content.map((part: AtifContentPart): NormalizedAtifContentBlock => {
      if (part && part.type === 'text' && typeof part.text === 'string') {
        return { kind: 'text', text: part.text };
      }
      if (part && part.type === 'image' && part.source) {
        return {
          kind: 'media',
          mediaKind: 'image',
          mediaType: part.source.media_type,
          path: part.source.path,
          raw: part,
        };
      }
      if (part && part.type === 'audio' && part.source) {
        const dur =
          'duration_sec' in part.source && typeof part.source.duration_sec === 'number'
            ? part.source.duration_sec
            : null;
        return {
          kind: 'media',
          mediaKind: 'audio',
          mediaType: part.source.media_type,
          path: part.source.path,
          durationSec: dur,
          raw: part,
        };
      }
      return { kind: 'json', value: part };
    });
  }
  return content === null || content === undefined ? [] : [{ kind: 'json', value: content }];
}

function normalizeV18Step(step: AtifStep): NormalizedAtifStep {
  const m = step.metrics;
  const metrics: NormalizedAtifStepMetrics | null = m
    ? {
        inputTokens: m.prompt_tokens ?? null,
        outputTokens: m.completion_tokens ?? null,
        cacheReadTokens: m.cached_tokens ?? null,
        costUsd: m.cost_usd ?? null,
        extra: m.extra ?? null,
      }
    : null;

  return {
    step_id: step.step_id,
    source: step.source,
    timestamp: step.timestamp ?? null,
    model_name: step.model_name ?? null,
    content: normalizeV18Content(step.message),
    message: step.message,
    reasoning_content: step.reasoning_content ?? null,
    reasoning_effort: step.reasoning_effort ?? null,
    tool_calls: step.tool_calls ?? null,
    observation: step.observation ?? null,
    is_copied_context: step.is_copied_context ?? null,
    llm_call_count: step.llm_call_count ?? null,
    metrics,
    extra: step.extra ?? null,
    unknownFields: extractUnknownKeys(step, ATIF_STEP_KNOWN_KEYS),
  };
}

export function normalizeV18Trajectory(raw: AtifTrajectory): NormalizedAtifTrajectory {
  const fm = raw.final_metrics;
  const finalMetrics: NormalizedAtifFinalMetrics | null = fm
    ? {
        total_steps: fm.total_steps ?? null,
        total_prompt_tokens: fm.total_prompt_tokens ?? null,
        total_cached_tokens: fm.total_cached_tokens ?? null,
        total_completion_tokens: fm.total_completion_tokens ?? null,
        total_cost_usd: fm.total_cost_usd ?? null,
        extra: fm.extra ?? null,
      }
    : null;

  const agentExtra = raw.agent?.extra ?? null;
  const subagents = Array.isArray(raw.subagent_trajectories)
    ? raw.subagent_trajectories
        .filter((s): s is AtifTrajectory => isPlainObject(s) && Array.isArray(s.steps))
        .map((s) => normalizeV18Trajectory(s))
    : null;

  return {
    schemaVersion: raw.schema_version ?? 'ATIF-v1.8',
    fileFormat: 'json',
    sessionId: raw.session_id ?? null,
    trajectoryId: raw.trajectory_id ?? null,
    continuedTrajectoryRef: raw.continued_trajectory_ref ?? null,
    agent: {
      name: raw.agent?.name ?? 'unknown',
      version: raw.agent?.version ?? null,
      model_name: raw.agent?.model_name ?? null,
      extra: agentExtra,
    },
    scionAttribution: findScionExtraV18(agentExtra),
    finalMetrics,
    notes: raw.notes ?? null,
    extra: raw.extra ?? null,
    unknownFields: extractUnknownKeys(raw, ATIF_TRAJECTORY_KNOWN_KEYS),
    steps: raw.steps.map((s) => normalizeV18Step(s)),
    subagentTrajectories: subagents && subagents.length > 0 ? subagents : null,
  };
}

// ---------------------------------------------------------------------------
// Normalization: ATIF-v2.0 NDJSON -> NormalizedAtifTrajectory
// ---------------------------------------------------------------------------

function normalizeV2ContentParts(
  parts: readonly AtifV2ContentPart[] | null | undefined
): NormalizedAtifContentBlock[] {
  if (!Array.isArray(parts) || parts.length === 0) return [];
  const out: NormalizedAtifContentBlock[] = [];
  for (const part of parts) {
    if (!isPlainObject(part)) {
      out.push({ kind: 'json', value: part });
      continue;
    }
    switch (part.type) {
      case 'text':
        if (typeof part.text === 'string') {
          out.push({ kind: 'text', text: part.text });
        } else {
          out.push({ kind: 'json', value: part });
        }
        break;
      case 'reasoning': {
        const r = isPlainObject(part.reasoning) ? part.reasoning : null;
        const text =
          typeof r?.text === 'string' ? r.text : typeof part.text === 'string' ? part.text : '';
        out.push({
          kind: 'reasoning',
          text,
          summarized: typeof r?.summarized === 'boolean' ? r.summarized : null,
        });
        break;
      }
      case 'data':
        out.push({ kind: 'data', data: part.data });
        break;
      case 'action':
        if (typeof part.action_id === 'string') {
          out.push({ kind: 'action_ref', actionId: part.action_id });
        } else {
          out.push({ kind: 'json', value: part });
        }
        break;
      case 'image':
      case 'audio':
      case 'video':
      case 'document': {
        const src = isPlainObject(part.source) ? part.source : null;
        const blob = isPlainObject(src?.blob) ? src.blob : null;
        const mediaType =
          (typeof src?.media_type === 'string' ? src.media_type : null) ??
          (typeof blob?.media_type === 'string' ? blob.media_type : null);
        const path =
          (typeof src?.path === 'string' ? src.path : null) ??
          (typeof src?.uri === 'string' ? src.uri : null) ??
          (typeof src?.url === 'string' ? src.url : null) ??
          (typeof blob?.sha256 === 'string' ? `sha256:${blob.sha256}` : null);
        const durationSec = typeof src?.duration_sec === 'number' ? src.duration_sec : null;
        out.push({
          kind: 'media',
          mediaKind: part.type,
          mediaType,
          path,
          durationSec,
          raw: part,
        });
        break;
      }
      default:
        out.push({ kind: 'json', value: part });
        break;
    }
  }
  return out;
}

function normalizeV2Action(action: AtifV2Action): NormalizedAtifAction {
  return {
    actionId: action.action_id,
    name: action.name,
    executor: action.executor ?? null,
    errored: action.errored ?? null,
    error: action.error ?? null,
    arguments: action.arguments ?? null,
    output: Array.isArray(action.output) ? normalizeV2ContentParts(action.output) : null,
    extra: action.extensions ?? null,
  };
}

function normalizeV2Step(step: AtifV2Step): NormalizedAtifStep {
  const m = step.metrics;
  const metrics: NormalizedAtifStepMetrics | null = m
    ? {
        inputTokens: m.input_tokens ?? null,
        outputTokens: m.output_tokens ?? null,
        cacheReadTokens: m.cache_read_tokens ?? null,
        cacheWriteTokens: m.cache_write_tokens ?? null,
        reasoningTokens: m.reasoning_tokens ?? null,
        costUsd: m.cost_usd ?? null,
        durationMs: m.duration_ms ?? null,
        extra: m.extensions ?? null,
      }
    : null;

  return {
    step_id: step.step_id,
    source: step.source,
    timestamp: step.start_time ?? null,
    end_time: step.end_time ?? null,
    model_name: step.model?.name ?? null,
    content: normalizeV2ContentParts(step.content),
    reasoning_effort: step.model?.reasoning_effort ?? null,
    actions: Array.isArray(step.actions) ? step.actions.map((a) => normalizeV2Action(a)) : null,
    compaction: step.compaction ?? null,
    error: step.error ?? null,
    stop_reason: step.stop_reason ?? null,
    metrics,
    extensions: step.extensions ?? null,
    unknownFields: extractUnknownKeys(step, ATIF_V2_STEP_KNOWN_KEYS),
  };
}

function normalizeV2FinalMetrics(
  fm: AtifV2FinalMetrics | null | undefined
): NormalizedAtifFinalMetrics | null {
  if (!fm) return null;
  return {
    total_steps: fm.total_steps ?? null,
    total_prompt_tokens: fm.total_input_tokens ?? null,
    total_cached_tokens: fm.total_cache_read_tokens ?? null,
    total_completion_tokens: fm.total_output_tokens ?? null,
    total_cache_write_tokens: fm.total_cache_write_tokens ?? null,
    total_reasoning_tokens: fm.total_reasoning_tokens ?? null,
    total_cost_usd: fm.total_cost_usd ?? null,
    extra: fm.extensions ?? null,
  };
}

interface TrajectoryAccumulator {
  trajectoryId: string;
  sessionId: string | null;
  raw: AtifV2Trajectory | null;
  steps: NormalizedAtifStep[];
}

function parseV2TrajectoriesNDJSON(
  text: string,
  maxLineBytes: number,
  maxSteps: number,
  maxNodes: number,
  maxDepth: number
): NormalizedAtifTrajectory {
  let pos = 0;
  const len = text.length;
  let lineNum = 0;
  let totalSteps = 0;
  let totalNodes = 0;

  let meta: AtifV2DocumentMeta | null = null;
  let defaultSessionId: string | null = null;
  const sessions = new Map<string, AtifV2Session>();
  const trajOrder: string[] = [];
  const trajMap = new Map<string, TrajectoryAccumulator>();

  const getOrCreateTrajectory = (
    trajId: string,
    sessionId: string | null
  ): TrajectoryAccumulator => {
    let acc = trajMap.get(trajId);
    if (!acc) {
      acc = { trajectoryId: trajId, sessionId, raw: null, steps: [] };
      trajMap.set(trajId, acc);
      trajOrder.push(trajId);
    } else if (!acc.sessionId && sessionId) {
      acc.sessionId = sessionId;
    }
    return acc;
  };

  while (pos < len) {
    const nl = text.indexOf('\n', pos);
    const end = nl === -1 ? len : nl;
    let rawLine = text.slice(pos, end);
    pos = nl === -1 ? len : nl + 1;
    lineNum++;

    if (rawLine.endsWith('\r')) {
      rawLine = rawLine.slice(0, -1);
    }
    const trimmed = rawLine.trim();
    if (trimmed.length === 0) continue;

    const lineBytes = utf8ByteLength(rawLine);
    if (lineBytes > maxLineBytes) {
      throw new AtifTooLargeError(
        'line_size',
        `ATIF NDJSON line ${formatCount(lineNum)} (${formatCount(lineBytes)} bytes) exceeds browser viewer limit (${formatCount(maxLineBytes)} bytes)`
      );
    }

    let parsed: unknown;
    try {
      parsed = JSON.parse(trimmed);
    } catch (err) {
      const detail = err instanceof Error ? err.message : 'invalid JSON';
      throw new Error(`Failed to parse ATIF NDJSON line ${lineNum}: ${detail}`, { cause: err });
    }

    if (!isPlainObject(parsed)) {
      throw new Error(`ATIF NDJSON line ${lineNum} must be a JSON object`);
    }

    const remainingNodes = maxNodes - totalNodes;
    if (remainingNodes <= 0) {
      throw new AtifTooLargeError(
        'node_count',
        `ATIF trajectory exceeds the browser viewer limit of ${formatCount(maxNodes)} JSON nodes (deeply nested or overly complex payload)`
      );
    }
    totalNodes += countJsonNodesBounded(parsed, remainingNodes, maxDepth);

    const recType = typeof parsed.type === 'string' ? parsed.type : '';
    const recSessionId = typeof parsed.session_id === 'string' ? parsed.session_id : null;
    const recTrajectoryId = typeof parsed.trajectory_id === 'string' ? parsed.trajectory_id : null;

    switch (recType) {
      case 'meta': {
        if (isPlainObject(parsed.meta)) {
          meta = parsed.meta as AtifV2DocumentMeta;
          if (meta.document_type === 'events') {
            throw new Error(EVENT_MODE_UNSUPPORTED_ERROR);
          }
        }
        break;
      }
      case 'event':
        throw new Error(EVENT_MODE_UNSUPPORTED_ERROR);
      case 'session': {
        if (recSessionId) {
          if (!defaultSessionId) defaultSessionId = recSessionId;
          if (isPlainObject(parsed.session)) {
            sessions.set(recSessionId, parsed.session);
          }
        }
        break;
      }
      case 'trajectory': {
        const trajId = recTrajectoryId || recSessionId || `trajectory-${trajOrder.length + 1}`;
        const acc = getOrCreateTrajectory(trajId, recSessionId ?? defaultSessionId);
        if (isPlainObject(parsed.trajectory)) {
          acc.raw = parsed.trajectory as AtifV2Trajectory;
        }
        break;
      }
      case 'step': {
        if (!isPlainObject(parsed.step)) {
          throw new Error(`ATIF NDJSON line ${lineNum}: step record is missing a step object`);
        }
        totalSteps++;
        if (totalSteps > maxSteps) {
          throw new AtifTooLargeError(
            'step_count',
            `ATIF trajectory exceeds the browser viewer limit of ${formatCount(maxSteps)} steps`
          );
        }
        const trajId = recTrajectoryId || trajOrder[0] || recSessionId || 'trajectory-1';
        const acc = getOrCreateTrajectory(trajId, recSessionId ?? defaultSessionId);
        acc.steps.push(normalizeV2Step(parsed.step as AtifV2Step));
        break;
      }
      default:
        // Forward-compatible lenient reader: skip unknown record types (and standalone extension records).
        break;
    }
  }

  if (trajOrder.length === 0) {
    throw new Error('ATIF v2.0 payload contains no trajectories or steps');
  }

  const schemaVersion = meta?.schema_version || 'ATIF-v2.0';
  const normalizedList: NormalizedAtifTrajectory[] = trajOrder.map((trajId) => {
    const acc = trajMap.get(trajId)!;
    const raw = acc.raw;
    const sessionId = acc.sessionId ?? defaultSessionId;
    const session = sessionId ? sessions.get(sessionId) : undefined;
    const scionAttribution =
      findExtensionCaseInsensitive(raw?.extensions, 'io.scion.trajectory') ??
      findExtensionCaseInsensitive(session?.extensions, 'io.scion.trajectory') ??
      findExtensionCaseInsensitive(meta?.extensions, 'io.scion.trajectory');

    return {
      schemaVersion,
      fileFormat: 'jsonl',
      sessionId,
      trajectoryId: acc.trajectoryId,
      title: raw?.title ?? session?.title ?? null,
      status: raw?.status ?? null,
      parentTrajectoryId: raw?.parent_trajectory_id ?? null,
      parentReason: raw?.parent_reason ?? null,
      agent: {
        name: raw?.agent?.name ?? 'unknown',
        version: raw?.agent?.version ?? null,
        model_name: raw?.agent?.model?.name ?? null,
        role: raw?.agent?.role ?? null,
        extensions: raw?.agent?.extensions ?? null,
      },
      scionAttribution,
      finalMetrics: normalizeV2FinalMetrics(raw?.final_metrics ?? session?.final_metrics),
      notes: raw?.notes ?? null,
      extensions: raw?.extensions ?? null,
      unknownFields: raw ? extractUnknownKeys(raw, ATIF_V2_TRAJECTORY_KNOWN_KEYS) : null,
      steps: acc.steps,
    };
  });

  // Choose primary/trunk trajectory: first without a parent, else first declared.
  const primaryIdx = normalizedList.findIndex((t) => !t.parentTrajectoryId);
  const primary = normalizedList[primaryIdx >= 0 ? primaryIdx : 0];
  if (normalizedList.length > 1) {
    return {
      ...primary,
      trajectories: normalizedList,
    };
  }
  return primary;
}

/**
 * Decompresses (when gzipped), UTF-8 decodes, detects ATIF v1.8 JSON vs v2.0
 * NDJSON via ATIF's 4-step detector, validates against byte, line-length,
 * step-count, JSON node-count, and nesting-depth caps, and returns a
 * `NormalizedAtifTrajectory`.
 */
export async function parseAndValidateAtifPayload(
  rawBytes: Uint8Array,
  opts: ParseAtifPayloadOptions = {}
): Promise<NormalizedAtifTrajectory> {
  const maxDecompressedBytes = opts.maxDecompressedBytes ?? MAX_ATIF_DECOMPRESSED_BYTES;
  const maxLineBytes = opts.maxLineBytes ?? MAX_ATIF_NDJSON_LINE_BYTES;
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
  const detected = detectAtifFormat(text);

  if (detected === 'v2_events') {
    throw new Error(EVENT_MODE_UNSUPPORTED_ERROR);
  }

  if (detected === 'v2_trajectories') {
    return parseV2TrajectoriesNDJSON(text, maxLineBytes, maxSteps, maxNodes, maxDepth);
  }

  // ATIF v1.8 JSON
  let parsed: unknown;
  try {
    parsed = JSON.parse(text);
  } catch (err) {
    const detail = err instanceof Error ? err.message : 'invalid JSON';
    throw new Error(`Failed to parse ATIF JSON: ${detail}`, { cause: err });
  }

  if (!isPlainObject(parsed)) {
    throw new Error('ATIF payload must be a JSON object');
  }
  if (!Array.isArray(parsed.steps)) {
    throw new Error('ATIF payload is missing a steps array');
  }
  if (parsed.steps.length > maxSteps) {
    throw new AtifTooLargeError(
      'step_count',
      `ATIF trajectory has ${formatCount(parsed.steps.length)} steps, exceeding the browser viewer limit of ${formatCount(maxSteps)} steps`
    );
  }

  countJsonNodesBounded(parsed, maxNodes, maxDepth);

  return normalizeV18Trajectory(parsed as AtifTrajectory);
}
