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
 * TypeScript types for ATIF (Agent Trajectory Interchange Format):
 * - Raw ATIF-v1.8 JSON types (matching pkg/trajectory/atif/v1_8/schema.json)
 * - Raw ATIF-v2.0 NDJSON record types (matching pkg/trajectory/atif/v2/schemas/)
 * - Normalized internal UI view model (`NormalizedAtifTrajectory`) consumed by
 *   the browser Audit UI viewer component.
 *
 * All parsed objects may also carry unknown keys from future schema versions;
 * UI code should extract unknown fields safely rather than failing to render.
 */

// ---------------------------------------------------------------------------
// ATIF-v1.8 Raw Types
// ---------------------------------------------------------------------------

export interface AtifImageSource {
  media_type: string;
  path: string;
}

export interface AtifAudioSource {
  media_type: string;
  path: string;
  duration_sec?: number | null;
}

export interface AtifContentPart {
  type: 'text' | 'image' | 'audio' | (string & Record<never, never>);
  text?: string | null;
  source?: AtifImageSource | AtifAudioSource | null;
  [key: string]: unknown;
}

export type AtifMessageContent = string | AtifContentPart[];

export interface AtifAgentConfig {
  name: string;
  version: string;
  model_name?: string | null;
  tool_definitions?: Record<string, unknown>[] | null;
  extra?: Record<string, unknown> | null;
  [key: string]: unknown;
}

export interface AtifMetrics {
  prompt_tokens?: number | null;
  cached_tokens?: number | null;
  completion_tokens?: number | null;
  cost_usd?: number | null;
  prompt_token_ids?: number[] | null;
  completion_token_ids?: number[] | null;
  logprobs?: number[] | null;
  extra?: Record<string, unknown> | null;
  [key: string]: unknown;
}

export interface AtifFinalMetrics {
  total_steps?: number | null;
  total_prompt_tokens?: number | null;
  total_cached_tokens?: number | null;
  total_completion_tokens?: number | null;
  total_cost_usd?: number | null;
  extra?: Record<string, unknown> | null;
  [key: string]: unknown;
}

export interface AtifToolCall {
  tool_call_id: string;
  function_name: string;
  arguments: Record<string, unknown>;
  extra?: Record<string, unknown> | null;
  [key: string]: unknown;
}

export interface AtifSubagentTrajectoryRef {
  trajectory_id?: string | null;
  trajectory_path?: string | null;
  session_id?: string | null;
  extra?: Record<string, unknown> | null;
  [key: string]: unknown;
}

export interface AtifObservationResult {
  source_call_id?: string | null;
  content?: AtifMessageContent | null;
  subagent_trajectory_ref?: AtifSubagentTrajectoryRef[] | null;
  extra?: Record<string, unknown> | null;
  [key: string]: unknown;
}

export interface AtifObservation {
  results: AtifObservationResult[];
  [key: string]: unknown;
}

export type AtifStepSource = 'system' | 'user' | 'agent' | (string & Record<never, never>);

export interface AtifStep {
  step_id: number;
  source: AtifStepSource;
  message: AtifMessageContent;
  timestamp?: string | null;
  model_name?: string | null;
  reasoning_content?: string | null;
  reasoning_effort?: string | number | null;
  tool_calls?: AtifToolCall[] | null;
  observation?: AtifObservation | null;
  metrics?: AtifMetrics | null;
  is_copied_context?: boolean | null;
  llm_call_count?: number | null;
  extra?: Record<string, unknown> | null;
  [key: string]: unknown;
}

export interface AtifTrajectory {
  schema_version?: string;
  session_id?: string | null;
  trajectory_id?: string | null;
  continued_trajectory_ref?: string | null;
  agent: AtifAgentConfig;
  steps: AtifStep[];
  final_metrics?: AtifFinalMetrics | null;
  notes?: string | null;
  extra?: Record<string, unknown> | null;
  subagent_trajectories?: AtifTrajectory[] | null;
  [key: string]: unknown;
}

/** Known top-level keys in ATIF-v1.8 Trajectory (used to surface schema-unknown keys). */
export const ATIF_TRAJECTORY_KNOWN_KEYS: ReadonlySet<string> = new Set([
  'schema_version',
  'session_id',
  'trajectory_id',
  'continued_trajectory_ref',
  'agent',
  'steps',
  'final_metrics',
  'notes',
  'extra',
  'subagent_trajectories',
]);

/** Known keys in ATIF-v1.8 Step (used to surface schema-unknown keys). */
export const ATIF_STEP_KNOWN_KEYS: ReadonlySet<string> = new Set([
  'step_id',
  'source',
  'message',
  'timestamp',
  'model_name',
  'reasoning_content',
  'reasoning_effort',
  'tool_calls',
  'observation',
  'metrics',
  'is_copied_context',
  'llm_call_count',
  'extra',
]);

// ---------------------------------------------------------------------------
// ATIF-v2.0 Raw NDJSON Types
// ---------------------------------------------------------------------------

export type AtifV2Extensions = Record<string, Record<string, unknown>>;

export interface AtifV2DocumentMeta {
  schema_version: string;
  document_type: 'trajectories' | 'events' | (string & Record<never, never>);
  create_time?: string | null;
  manifest?: Record<string, unknown> | null;
  extensions?: AtifV2Extensions | null;
  [key: string]: unknown;
}

export interface AtifV2ModelMetadata {
  name?: string | null;
  provider?: string | null;
  version?: string | null;
  reasoning_effort?: string | null;
  reasoning_budget?: number | null;
  context_window_tokens?: number | null;
  extensions?: AtifV2Extensions | null;
  [key: string]: unknown;
}

export interface AtifV2AgentMetadata {
  name: string;
  version?: string | null;
  role?: string | null;
  identifier?: string | null;
  model?: AtifV2ModelMetadata | null;
  extensions?: AtifV2Extensions | null;
  [key: string]: unknown;
}

export interface AtifV2ErrorInfo {
  code?: string | null;
  message?: string | null;
  extensions?: AtifV2Extensions | null;
  [key: string]: unknown;
}

export interface AtifV2CompactionInfo {
  trigger?: string | null;
  boundary?: string | null;
  event_id_start?: string | null;
  event_id_end?: string | null;
  step_id_start?: number | null;
  step_id_end?: number | null;
  summary?: string | null;
  tokens_before?: number | null;
  tokens_after?: number | null;
  compaction_trajectory_id?: string | null;
  extensions?: AtifV2Extensions | null;
  [key: string]: unknown;
}

export interface AtifV2Metrics {
  input_tokens?: number | null;
  output_tokens?: number | null;
  cache_read_tokens?: number | null;
  cache_write_tokens?: number | null;
  reasoning_tokens?: number | null;
  cost_usd?: number | null;
  cost_source?: string | null;
  retry_count?: number | null;
  time_to_first_token_ms?: number | null;
  duration_ms?: number | null;
  response_id?: string | null;
  extensions?: AtifV2Extensions | null;
  [key: string]: unknown;
}

export interface AtifV2FinalMetrics {
  total_input_tokens?: number | null;
  total_output_tokens?: number | null;
  total_cache_read_tokens?: number | null;
  total_cache_write_tokens?: number | null;
  total_reasoning_tokens?: number | null;
  total_cost_usd?: number | null;
  cost_source?: string | null;
  total_steps?: number | null;
  total_llm_calls?: number | null;
  total_duration_ms?: number | null;
  extensions?: AtifV2Extensions | null;
  [key: string]: unknown;
}

export interface AtifV2ReasoningContent {
  text?: string | null;
  summarized?: boolean | null;
  signature?: string | null;
  [key: string]: unknown;
}

export interface AtifV2MediaSource {
  media_type?: string | null;
  path?: string | null;
  uri?: string | null;
  url?: string | null;
  duration_sec?: number | null;
  blob?: { sha256?: string; size_bytes?: number; media_type?: string } | null;
  [key: string]: unknown;
}

export interface AtifV2ContentPart {
  type:
    | 'text'
    | 'reasoning'
    | 'data'
    | 'image'
    | 'audio'
    | 'video'
    | 'document'
    | 'action'
    | (string & Record<never, never>);
  text?: string | null;
  reasoning?: AtifV2ReasoningContent | null;
  data?: unknown;
  source?: AtifV2MediaSource | null;
  action_id?: string | null;
  [key: string]: unknown;
}

export interface AtifV2Action {
  action_id: string;
  name: string;
  type?: string | null;
  parent_action_id?: string | null;
  executor?: string | null;
  environment_name?: string | null;
  errored?: boolean | null;
  error?: AtifV2ErrorInfo | null;
  uri?: string | null;
  arguments?: Record<string, unknown> | null;
  output?: AtifV2ContentPart[] | null;
  canonical?: Record<string, unknown> | null;
  model?: AtifV2ModelMetadata | null;
  metrics?: AtifV2Metrics | null;
  start_time?: string | null;
  end_time?: string | null;
  modified_fields?: Record<string, unknown> | null;
  extensions?: AtifV2Extensions | null;
  [key: string]: unknown;
}

export interface AtifV2Step {
  step_id: number;
  event_ids?: string[] | null;
  original_trajectory_id?: string | null;
  original_trajectory_reason?: string | null;
  source: AtifStepSource;
  agent_name?: string | null;
  start_time?: string | null;
  end_time?: string | null;
  model?: AtifV2ModelMetadata | null;
  compaction?: AtifV2CompactionInfo | null;
  content?: AtifV2ContentPart[] | null;
  actions?: AtifV2Action[] | null;
  citations?: Record<string, unknown>[] | null;
  error?: AtifV2ErrorInfo | null;
  stop_reason?: string | null;
  metrics?: AtifV2Metrics | null;
  modified_fields?: Record<string, unknown> | null;
  extensions?: AtifV2Extensions | null;
  [key: string]: unknown;
}

export interface AtifV2Session {
  title?: string | null;
  start_time?: string | null;
  end_time?: string | null;
  final_metrics?: AtifV2FinalMetrics | null;
  tags?: string[] | null;
  extensions?: AtifV2Extensions | null;
  [key: string]: unknown;
}

export interface AtifV2Trajectory {
  parent_trajectory_id?: string | null;
  parent_reason?: string | null;
  parent_event_id?: string | null;
  parent_action_id?: string | null;
  parent_step_id?: number | null;
  parent_steps_excluded?: boolean | null;
  ancestor_trajectory_ids?: string[] | null;
  child_trajectory_ids?: string[] | null;
  trajectory_depth?: number | null;
  version?: string | null;
  title?: string | null;
  status?: string | null;
  error?: AtifV2ErrorInfo | null;
  start_time?: string | null;
  end_time?: string | null;
  agent: AtifV2AgentMetadata;
  environments?: Record<string, unknown>[] | null;
  step_count?: number | null;
  first_step_id?: number | null;
  final_metrics?: AtifV2FinalMetrics | null;
  tags?: string[] | null;
  notes?: string | null;
  modified_fields?: Record<string, unknown> | null;
  extensions?: AtifV2Extensions | null;
  [key: string]: unknown;
}

export interface AtifV2Record {
  type:
    | 'meta'
    | 'session'
    | 'trajectory'
    | 'step'
    | 'event'
    | 'extension'
    | (string & Record<never, never>);
  session_id?: string | null;
  trajectory_id?: string | null;
  meta?: AtifV2DocumentMeta | null;
  session?: AtifV2Session | null;
  trajectory?: AtifV2Trajectory | null;
  step?: AtifV2Step | null;
  event?: Record<string, unknown> | null;
  extensions?: AtifV2Extensions | null;
  [key: string]: unknown;
}

/** Known keys in ATIF-v2.0 Trajectory (used to surface schema-unknown keys). */
export const ATIF_V2_TRAJECTORY_KNOWN_KEYS: ReadonlySet<string> = new Set([
  'parent_trajectory_id',
  'parent_reason',
  'parent_event_id',
  'parent_action_id',
  'parent_step_id',
  'parent_steps_excluded',
  'ancestor_trajectory_ids',
  'child_trajectory_ids',
  'trajectory_depth',
  'version',
  'title',
  'principal',
  'status',
  'error',
  'start_time',
  'end_time',
  'agent',
  'environments',
  'step_count',
  'first_step_id',
  'final_metrics',
  'tags',
  'notes',
  'modified_fields',
  'extensions',
]);

/** Known keys in ATIF-v2.0 Step (used to surface schema-unknown keys). */
export const ATIF_V2_STEP_KNOWN_KEYS: ReadonlySet<string> = new Set([
  'step_id',
  'event_ids',
  'original_trajectory_id',
  'original_trajectory_reason',
  'source',
  'agent_name',
  'start_time',
  'end_time',
  'model',
  'compaction',
  'content',
  'actions',
  'citations',
  'error',
  'stop_reason',
  'metrics',
  'modified_fields',
  'extensions',
]);

// ---------------------------------------------------------------------------
// Normalized Internal UI View Model (v1.8 + v2.0)
// ---------------------------------------------------------------------------

export type AtifFileFormat = 'json' | 'jsonl';

export type NormalizedAtifContentBlock =
  | { kind: 'text'; text: string }
  | {
      kind: 'reasoning';
      text: string;
      effort?: string | number | null;
      summarized?: boolean | null;
    }
  | {
      kind: 'media';
      mediaKind: 'image' | 'audio' | 'video' | 'document';
      mediaType?: string | null;
      path?: string | null;
      durationSec?: number | null;
      raw?: unknown;
    }
  | { kind: 'data'; data: unknown }
  | { kind: 'action_ref'; actionId: string }
  | { kind: 'json'; value: unknown };

export interface NormalizedAtifAction {
  actionId: string;
  name: string;
  executor?: string | null;
  errored?: boolean | null;
  error?: AtifV2ErrorInfo | null;
  arguments?: Record<string, unknown> | null;
  output?: NormalizedAtifContentBlock[] | null;
  extra?: Record<string, unknown> | null;
}

export interface NormalizedAtifStepMetrics {
  inputTokens?: number | null;
  outputTokens?: number | null;
  cacheReadTokens?: number | null;
  cacheWriteTokens?: number | null;
  reasoningTokens?: number | null;
  costUsd?: number | null;
  durationMs?: number | null;
  extra?: Record<string, unknown> | null;
}

export interface NormalizedAtifFinalMetrics {
  total_steps?: number | null;
  total_prompt_tokens?: number | null;
  total_cached_tokens?: number | null;
  total_completion_tokens?: number | null;
  total_cache_write_tokens?: number | null;
  total_reasoning_tokens?: number | null;
  total_cost_usd?: number | null;
  extra?: Record<string, unknown> | null;
}

export interface NormalizedAtifAgent {
  name: string;
  version?: string | null;
  model_name?: string | null;
  role?: string | null;
  extra?: Record<string, unknown> | null;
  extensions?: AtifV2Extensions | null;
}

export interface NormalizedAtifStep {
  step_id: number;
  source: AtifStepSource;
  timestamp?: string | null;
  end_time?: string | null;
  model_name?: string | null;
  /** Unified content blocks rendered in step body (normalized from v1.8 message or v2.0 content[]). */
  content: NormalizedAtifContentBlock[];
  /** Preserved v1.8 message when source was ATIF-v1.8. */
  message?: AtifMessageContent | undefined;
  /** Preserved v1.8 reasoning content when present. */
  reasoning_content?: string | null;
  reasoning_effort?: string | number | null;
  /** Preserved v1.8 tool calls. */
  tool_calls?: AtifToolCall[] | null;
  /** Preserved v1.8 observations. */
  observation?: AtifObservation | null;
  /** ATIF-v2.0 colocated actions (call + output + error state). */
  actions?: NormalizedAtifAction[] | null;
  /** ATIF-v2.0 compaction boundary info. */
  compaction?: AtifV2CompactionInfo | null;
  error?: AtifV2ErrorInfo | null;
  stop_reason?: string | null;
  is_copied_context?: boolean | null;
  llm_call_count?: number | null;
  metrics?: NormalizedAtifStepMetrics | null;
  extra?: Record<string, unknown> | null;
  extensions?: AtifV2Extensions | null;
  unknownFields?: Record<string, unknown> | null;
}

export interface NormalizedAtifTrajectory {
  schemaVersion: string;
  fileFormat: AtifFileFormat;
  sessionId?: string | null;
  trajectoryId?: string | null;
  title?: string | null;
  status?: string | null;
  parentTrajectoryId?: string | null;
  parentReason?: string | null;
  continuedTrajectoryRef?: string | null;
  agent: NormalizedAtifAgent;
  /** Authoritative Scion attribution extracted from agent.extra.scion (v1.8) or extensions["io.scion.trajectory"] (v2.0). */
  scionAttribution?: Record<string, unknown> | null;
  finalMetrics?: NormalizedAtifFinalMetrics | null;
  notes?: string | null;
  extra?: Record<string, unknown> | null;
  extensions?: AtifV2Extensions | null;
  unknownFields?: Record<string, unknown> | null;
  steps: NormalizedAtifStep[];
  /** Embedded subagent trajectories (ATIF-v1.8). */
  subagentTrajectories?: NormalizedAtifTrajectory[] | null;
  /** All trajectories present in a multi-trajectory ATIF-v2.0 NDJSON file. */
  trajectories?: NormalizedAtifTrajectory[] | null;
}
