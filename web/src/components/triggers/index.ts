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

export * from './types.js';
export * from './source-extensions.js';
export {
  ScionTriggerWhereEditor,
  DEFAULT_WHERE_DIALECT_RENDERERS,
  SYSTEM_ONE_ROW_RENDERER,
  SYSTEM_ONE_REACHABILITY_HINT,
  TRIGGER_SYSTEM_ONE_MAX_BYTES,
  readSystemOneSpecInstance,
  readSystemOneSpecPool,
  writeSystemOneSpecInstance,
  type WhereDialectRenderContext,
  type WhereDialectRowRenderer,
  type WhereDialectRendererMap,
} from './where-editor.js';
export {
  ScionTriggerActionEditor,
  createDefaultMessageAction,
  createDefaultDispatchAction,
} from './action-editor.js';
export {
  ScionTriggerNotifyEditor,
  ALL_NOTIFY_OUTCOMES,
  DEFAULT_NOTIFY_OUTCOMES,
  createDefaultNotifySpec,
  normalizeNotifySpec,
} from './notify-editor.js';
export {
  ScionTriggerMatchTrace,
  TRIGGER_OUTCOME_LABELS,
  TRIGGER_REASON_LABELS,
  TRIGGER_ROLE_LABELS,
  TRIGGER_DIALECT_LABELS,
  ENRICHMENT_STATUS_LABELS,
  MAX_TRACE_CANDIDATES,
  MAX_TRACE_STEPS_PER_CANDIDATE,
  MAX_TRACE_UNEXECUTED_PER_CANDIDATE,
  MAX_TRACE_ACTIONS_PER_CANDIDATE,
  MAX_TRACE_NOTES,
  MAX_TRACE_EVENT_ATTRIBUTES,
  adaptCandidateToStepTrace,
  capCandidates,
} from './trigger-match-trace.js';
export { ScionTriggerPreviewDialog } from './trigger-preview-dialog.js';
