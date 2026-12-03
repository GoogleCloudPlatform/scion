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
 * Admin Access Settings page (`/admin/access-settings`).
 *
 * Scoped subclass of `ScionPageAdminServerConfig` covering hub access and
 * identity policy: Sign-in (User Access Mode, Admin Emails, OAuth Providers,
 * Development Auth, Federation link), Agent & Broker Access (Agent Secrets,
 * Cross-Project Agent Messaging, Runtime Broker Policy), and GCP Identity
 * (IAM Permission Checking, GCP Service Account Minting, Per-Project Usage).
 */

import { customElement } from 'lit/decorators.js';
import { ScionPageAdminServerConfig, type ServerConfigScope } from './admin-server-config.js';

@customElement('scion-page-admin-access-settings')
export class ScionPageAdminAccessSettings extends ScionPageAdminServerConfig {
  protected override readonly scope: ServerConfigScope = 'access';
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-page-admin-access-settings': ScionPageAdminAccessSettings;
  }
}
