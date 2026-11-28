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
 * Leaf constants for GitHub trigger extensions.
 *
 * Kept separate from `./types.ts` so `register.ts` can load without pulling
 * `trigger-list.ts` into the `project-github` route bundle.
 */

export const GITHUB_SOURCE_KIND = 'github';
export const GITHUB_COMMAND_PRESET_ID = 'github.command';
