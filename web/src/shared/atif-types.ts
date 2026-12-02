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
 * TypeScript types for ATIF (Agent Trajectory Interchange Format) up to v1.8,
 * matching pkg/trajectory/atif/v1_8/schema.json.
 *
 * All parsed objects may also carry unknown keys from future schema versions;
 * UI code should extract unknown fields safely rather than failing to render.
 */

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
