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
 * Shared consumer-neutral System One authoring components (J16-1).
 *
 * Used by Triggers (`where-editor`, J16-2) and Message Policies (U2b).
 */

export {
  DEFAULT_MAX_SPEC_BYTES,
  DEFAULT_SPEC_PLACEHOLDER,
  ScionSystemOneSpecEditor,
  checkSpecJson,
  type SpecParseStatus,
  type SystemOneSpecError,
} from './spec-editor.js';

export {
  ScionSystemOneInstancePicker,
  classifyProjectInstances,
  formatInstanceStateLabel,
  type ClassifiedSystemOneInstance,
  type InstancesLoadedDetail,
  type SystemOneAvailableInstance,
} from './instance-picker.js';
