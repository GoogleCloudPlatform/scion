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

export type JiraServiceAccountState = 'ok' | 'auth_failed' | 'unverified';

export interface JiraServiceAccountStatus {
  state: JiraServiceAccountState;
  checked_at?: string;
  last_error_code?: string;
  mcp_ok?: boolean | null;
  mcp_read_ok?: boolean | null;
  mcp_error_code?: string;
}

export interface JiraServiceAccount {
  id: string;
  name: string;
  client_id: string;
  account_id: string;
  display_name: string;
  granted_scopes: string[];
  mcp_key_present: boolean;
  mcp_read_key_present: boolean;
  mcp_key_set_at?: string | null;
  mcp_read_key_set_at?: string | null;
  status: JiraServiceAccountStatus;
  assigned_project_count: number;
  assigned_projects: string[];
  created_by?: string;
  created: string;
  updated: string;
}

export interface JiraServiceAccountListResponse {
  service_accounts: JiraServiceAccount[];
  total: number;
}

export interface JiraServiceAccountCreateRequest {
  name: string;
  client_id: string;
  client_secret: string;
  mcp_api_key?: string;
  mcp_read_api_key?: string;
}

export interface JiraServiceAccountUpdateRequest {
  name?: string;
  client_id?: string;
  client_secret?: string;
  mcp_api_key?: string;
  mcp_read_api_key?: string;
  clear_mcp_api_key?: boolean;
  clear_mcp_read_api_key?: boolean;
  updated?: string;
}

export type JiraAccessLevel = 'read' | 'read_write';

export type JiraBindingState = 'ok' | 'proof_failed' | 'reproof_required' | 'site_mismatch';

export type JiraLinkState =
  | 'no_bindings'
  | 'ok'
  | 'proof_failed'
  | 'reproof_required'
  | 'binding_lost'
  | 'site_mismatch'
  | 'unverified';

export interface JiraLinkStatus {
  state: JiraLinkState;
  checked_at?: string;
  bindings?: Record<string, string>;
}

export interface JiraProjectBinding {
  id: string;
  cloud_id: string;
  jira_project_id: string;
  jira_project_key: string;
  verified_at?: string;
  verified_service_account_id?: string;
  checked_at?: string;
  state?: JiraBindingState;
  last_error_code?: string;
  error_code?: string;
  site_mismatch?: boolean;
}

export interface JiraAdminLinkItem {
  project_id: string;
  project_name: string;
  project_slug?: string;
  service_account_id: string;
  service_account_name: string;
  service_account_display_name: string;
  service_account_account_id: string;
  service_account_state: JiraServiceAccountState;
  access_level: JiraAccessLevel;
  triggers_enabled: boolean;
  status: JiraLinkStatus;
  effective_ready: boolean;
  bindings: JiraProjectBinding[];
  created: string;
  updated: string;
}

export interface JiraAdminLinksResponse {
  links: JiraAdminLinkItem[];
  total: number;
}

export interface ProjectJiraServiceAccount {
  id: string;
  name: string;
  display_name: string;
  account_id: string;
  status: JiraServiceAccountStatus;
}

export interface ProjectJiraReadModel {
  site_configured: boolean;
  cloud_id_resolved: boolean;
  site_url?: string;
  cloud_id?: string;
  linked: boolean;
  service_account?: ProjectJiraServiceAccount;
  access_level?: JiraAccessLevel;
  mcp_available: boolean;
  triggers_enabled: boolean;
  status?: JiraLinkStatus;
  effective_ready: boolean;
  bindings: JiraProjectBinding[];
  shared_with: string[];
  shared_with_hidden_count: number;
  can_bind: boolean;
  can_assign: boolean;
  updated?: string;
}

export interface JiraProjectLinkAssignRequest {
  service_account_id: string;
  access_level: JiraAccessLevel;
  updated?: string;
}

export interface JiraProjectBindingCreateRequest {
  jira_project_key: string;
}

export interface JiraProjectBindingCreateResponse {
  binding: JiraProjectBinding;
  created: boolean;
  updated?: boolean;
  status: JiraLinkStatus;
}
