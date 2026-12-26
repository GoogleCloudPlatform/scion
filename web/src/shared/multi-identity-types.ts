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
 * Shared TypeScript types for Multi-Identity User Profiles (ptone/scion#12661),
 * matching `pkg/hub/multiidentity/deps.go` and `pkg/store/store.go`.
 */

export interface LinkedIdentityView {
  id: string;
  provider: string;
  email: string;
  emailVerified: boolean;
  hostedDomain?: string;
  displayName?: string;
  avatarUrl?: string;
  isPrimary: boolean;
  isCurrentSession?: boolean;
  createdAt: string;
  lastLoginAt?: string | null;
}

export interface ListIdentitiesResponse {
  identities: LinkedIdentityView[];
  /**
   * Live DB-authoritative `server.auth.allow_self_service_merge` setting
   * returned by `GET /api/v1/users/me/identities` when available.
   * Defaults to `true` if omitted by an older response fixture.
   */
  allowSelfServiceMerge?: boolean;
}

export interface LinkStartResponse {
  authorizeUrl: string;
}

export interface UnlinkResponse {
  unlinkedIdentityId: string;
  newPrimaryIdentityId?: string;
  roleDemoted?: boolean;
  currentSessionInvalidated?: boolean;
}

export interface MergeUserSummary {
  id: string;
  email: string;
  displayName?: string;
  role: string;
  status: string;
}

export interface UserMergeCategoryCounts {
  identities: number;
  credentialsRevoked: number;
  groupMemberships: number;
  ownedGroups: number;
  roleBindings: number;
  policyBindings: number;
  accessConstraints: number;
  entitlementBindings: number;
  usageReservations: number;
  visitorExclusions: number;
  agents: number;
  projects: number;
  delegationEdges: number;
  delegationGrantsRevoked: number;
  agentHolds: number;
  automations: number;
  secrets: number;
  envVars: number;
  templates: number;
  skills: number;
  harnessConfigs: number;
  skillInjections: number;
  conversations: number;
  messages: number;
  notifications: number;
  decisionsAndRequests: number;
  singleRowTables: number;
  voiceRecords: number;
}

export type MergeConflictResolution = 'keep_target' | 'rename_source';

export interface UserMergeKeyConflict {
  category: string;
  key: string;
  defaultResolution: MergeConflictResolution;
}

export interface UserMergeSingleRowConflict {
  table: string;
  sourceActive?: boolean;
  warning: string;
}

export interface MergePreviewResponse {
  source: MergeUserSummary;
  target: MergeUserSummary;
  countsByCategory: UserMergeCategoryCounts;
  keyConflicts: UserMergeKeyConflict[];
  singleRowConflicts: UserMergeSingleRowConflict[];
  runningAgentIds?: string[];
  adminPromotionExpected?: boolean;
  resolutionDefaults: Record<string, string>;
  previewHash: string;
  expiresAt: string;
}

export interface UserMergeExecResult {
  moved?: Record<string, number>;
  deduplicated?: Record<string, number>;
  dropped?: Record<string, number>;
  renamed?: Record<string, Record<string, string>>;
  revoked?: Record<string, number>;
  droppedSecretKeys?: string[];
  historicalDmConversationIds?: string[];
}

export interface MergeCommitResponse {
  mergeId: string;
  sourceUserId: string;
  targetUserId: string;
  mode: 'admin' | 'self_service';
  previewHash: string;
  adminPromoted?: boolean;
  manifest?: UserMergeExecResult;
  mergedAt: string;
}

export interface UserMergeRecord {
  id: string;
  sourceUserId: string;
  targetUserId: string;
  initiatedByUserId: string;
  initiatedByIdentityId?: string;
  mode: 'admin' | 'self_service';
  status: string;
  sourceEmailSnapshot: string;
  targetEmailSnapshot: string;
  previewHash: string;
  manifestJson: string;
  mergedAt: string;
  rolledBackAt?: string | null;
  rolledBackByUserId?: string;
}

export interface ListUserMergesResponse {
  merges: UserMergeRecord[];
  nextCursor?: string;
  totalCount: number;
}

export interface ApiErrorEnvelope {
  error?: {
    code?: string;
    message?: string;
    details?: Record<string, unknown>;
  };
}

/**
 * Conflict resolution key format expected by the merge commit API:
 * `<category>:<key>` (matching `pkg/hub/multiidentity/merge.go`).
 */
export function mergeConflictKey(conflict: Pick<UserMergeKeyConflict, 'category' | 'key'>): string {
  return `${conflict.category}:${conflict.key}`;
}

/**
 * Parse a JSON error response body to extract its structured `code`, `message`,
 * and `details` (such as `reauthUrl` on `step_up_required`).
 */
export async function parseMultiIdentityApiError(
  res: Response,
  fallback: string
): Promise<{ code: string; message: string; details?: Record<string, unknown> }> {
  try {
    const data = (await res.json()) as ApiErrorEnvelope;
    const code = data?.error?.code ?? '';
    const message = data?.error?.message || fallback;
    const details = data?.error?.details;
    return details !== undefined ? { code, message, details } : { code, message };
  } catch {
    return { code: '', message: fallback };
  }
}

/**
 * Human-readable message for OAuth callback query parameter error codes
 * (`?link_error=...` and `?merge_error=...`).
 */
export function multiIdentityCallbackErrorMessage(code: string): string {
  switch (code) {
    case 'identity_already_claimed':
      return 'That Google account is already linked to another Scion profile. Use "Merge Another Account" to consolidate duplicate profiles.';
    case 'unauthorized_domain':
      return 'That Google account does not belong to an authorized domain for this hub.';
    case 'unverified_email':
      return 'Google did not report a verified email address for that account.';
    case 'oauth_denied':
      return 'Google sign-in was cancelled.';
    case 'oauth_not_configured':
      return 'Google OAuth is not configured on this hub.';
    case 'oauth_exchange_failed':
      return 'Could not verify the Google sign-in response. Please try again.';
    case 'invalid_state':
    case 'invalid_nonce':
      return 'The verification session expired or was already used. Please try again.';
    case 'session_revoked':
      return 'Your session changed during verification. Please sign in again and retry.';
    case 'rate_limit_exceeded':
      return 'Too many attempts. Please wait a minute and try again.';
    case 'service_account_not_allowed':
    case 'reserved_identity':
      return 'Service accounts and reserved identities cannot be linked or merged.';
    case 'self_service_merge_disabled':
      return 'Self-service account merge is disabled by hub policy. Contact a hub administrator.';
    case 'no_account_to_merge':
      return 'No existing Scion profile was found for that Google account. Use "Link Google Account" instead.';
    case 'merge_same_user':
      return 'That Google account is already linked to your current profile.';
    case 'merge_privilege_escalation':
      return 'Self-service merge cannot absorb a higher-privileged account. Contact a hub administrator to complete this merge.';
    case 'merge_domain_restricted':
      return 'The other account holds an identity outside this hub’s authorized domains. Contact a hub administrator to merge it.';
    case 'merge_federation_conflict':
      return 'Both accounts hold federation bindings and cannot be merged automatically.';
    case 'merge_ineligible_user':
      return 'One of the accounts is not eligible for merging.';
    case 'merge_blocked_running_agents':
      return 'Stop all running agents owned by the source account before merging.';
    case 'stale_merge_preview':
      return 'Account state changed since the preview was generated. Refresh the preview and try again.';
    case 'invalid_merge_ticket':
      return 'The merge verification ticket has expired or was already used. Start the merge again.';
    default:
      return `Account verification failed (${code}).`;
  }
}

/**
 * Non-zero category count entries for displaying a compact merge preview summary.
 */
export function nonZeroMergeCounts(
  counts: UserMergeCategoryCounts
): Array<{ label: string; count: number; highlight?: 'warning' }> {
  const entries: Array<{ label: string; count: number; highlight?: 'warning' }> = [
    { label: 'Linked identities', count: counts.identities },
    { label: 'Agents', count: counts.agents },
    { label: 'Projects', count: counts.projects },
    { label: 'Group memberships', count: counts.groupMemberships },
    { label: 'Owned groups', count: counts.ownedGroups },
    { label: 'Role bindings', count: counts.roleBindings },
    { label: 'Policy bindings', count: counts.policyBindings },
    { label: 'Access constraints', count: counts.accessConstraints },
    { label: 'Entitlement bindings', count: counts.entitlementBindings },
    { label: 'Usage reservations', count: counts.usageReservations },
    { label: 'Visitor exclusions', count: counts.visitorExclusions },
    { label: 'Delegation edges', count: counts.delegationEdges },
    { label: 'Agent holds', count: counts.agentHolds },
    { label: 'Automations (schedules/triggers)', count: counts.automations },
    { label: 'User secrets', count: counts.secrets },
    { label: 'User env vars', count: counts.envVars },
    { label: 'Templates', count: counts.templates },
    { label: 'Skills', count: counts.skills },
    { label: 'Harness configs', count: counts.harnessConfigs },
    { label: 'Skill injections', count: counts.skillInjections },
    { label: 'Conversations', count: counts.conversations },
    { label: 'Messages', count: counts.messages },
    { label: 'Notifications', count: counts.notifications },
    { label: 'Decisions & requests', count: counts.decisionsAndRequests },
    { label: 'Single-row preferences/workspaces', count: counts.singleRowTables },
    { label: 'Voice records', count: counts.voiceRecords },
    {
      label: 'Credentials revoked (PATs / API keys / MCP grants)',
      count: counts.credentialsRevoked,
      highlight: 'warning',
    },
    {
      label: 'Delegation grants revoked',
      count: counts.delegationGrantsRevoked,
      highlight: 'warning',
    },
  ];
  return entries.filter((e) => e.count > 0);
}
