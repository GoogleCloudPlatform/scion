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

export type SCIMDeleteMode = 'deactivate' | 'safe_delete';

/**
 * Response shape for GET and PUT /api/v1/admin/scim/config.
 */
export interface SCIMConfig {
  enabled: boolean;
  delete_mode: SCIMDeleteMode;
  max_tokens: number;
  token_max_expiry_days: number;
  rate_limit_per_minute: number;
}

/**
 * Partial update payload for PUT /api/v1/admin/scim/config.
 * Only included fields are modified on the hub.
 */
export interface SCIMConfigUpdateRequest {
  enabled?: boolean;
  delete_mode?: SCIMDeleteMode;
  max_tokens?: number;
  token_max_expiry_days?: number;
  rate_limit_per_minute?: number;
}

/**
 * Metadata record for a SCIM bearer token (raw token material is never returned here).
 */
export interface SCIMToken {
  id: string;
  name: string;
  prefix: string;
  created_by?: string;
  created: string;
  expires_at?: string;
  last_used?: string;
  revoked: boolean;
  revoked_at?: string;
  revoked_by?: string;
}

/**
 * Request body for POST /api/v1/admin/scim/tokens.
 */
export interface SCIMTokenCreateRequest {
  name: string;
  expires_in_days?: number;
  expires_at?: string;
}

/**
 * One-time response returned by POST /api/v1/admin/scim/tokens containing the
 * raw bearer token secret.
 */
export interface SCIMTokenCreateResponse extends SCIMToken {
  token: string;
}

/**
 * Paginated list response returned by GET /api/v1/admin/scim/tokens.
 */
export interface SCIMTokenListResponse {
  items: SCIMToken[];
  nextCursor?: string;
  totalCount: number;
}
