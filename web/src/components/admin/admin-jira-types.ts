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

export interface JiraReadiness {
  cloud_id_resolved: boolean;
  last_delivery_at?: string;
  last_delivery_result?: string;
}

export interface JiraConfigData {
  site_url: string;
  cloud_id: string;
  webhooks_enabled: boolean;
  mcp_enabled: boolean;
  mcp_url: string;
  api_base_url: string;
  auth_url: string;
  configured: boolean;
  webhook_secret_set: boolean;
  previous_secret_expires_at?: string;
  webhook_url: string;
  readiness: JiraReadiness;
  cloud_id_error?: string;
}

export interface JiraConfigUpdateRequest {
  site_url?: string;
  cloud_id?: string;
  webhooks_enabled?: boolean;
  mcp_enabled?: boolean;
  mcp_url?: string;
}

export interface JiraWebhookSecretRotateResponse {
  secret: string;
  previous_secret_expires_at?: string;
}
