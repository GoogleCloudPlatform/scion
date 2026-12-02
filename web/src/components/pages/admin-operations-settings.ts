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
 * Admin Operations Settings page (`/admin/operations-settings`).
 *
 * Scoped subclass of `ScionPageAdminServerConfig` covering runtime hub
 * operations: Agent Lifecycle, Chat & Decision retention, Observability
 * (Cloud Export, Hub Reporting, Hub Observability Export), and Experiments.
 */

import { customElement } from 'lit/decorators.js';
import { ScionPageAdminServerConfig, type ServerConfigScope } from './admin-server-config.js';

@customElement('scion-page-admin-operations-settings')
export class ScionPageAdminOperationsSettings extends ScionPageAdminServerConfig {
  protected override readonly scope: ServerConfigScope = 'operations';
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-admin-operations-settings': ScionPageAdminOperationsSettings;
  }
}
