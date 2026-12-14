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
 * Provider bootstrap module for Project Triggers source extensions.
 *
 * Source providers register themselves here with one side-effect import per
 * provider (e.g., `import './github/register.js';`). Each provider calls
 * `registerSourceKind`, `registerSourceEntryPoints`, `registerSourceCard`,
 * `registerEventColumns`, etc. from `./source-extensions.js` behind its own
 * experiment check, so future sources (such as Jira) plug into the Triggers
 * page Endpoints, Rules, Events, and History tabs without modifying
 * `project-triggers.ts`.
 */
import './agent-lifecycle/register.js';
import './chat/register.js';
import './github/register.js';
import './jira/register.js';
