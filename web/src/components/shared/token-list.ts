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
 * Shared Token List Component
 *
 * Full CRUD component for user access tokens. Renders a table with
 * create, revoke, and delete actions. A token is issued under one boundary:
 * a single project, or the hub (any project the user can currently
 * access). Shows a one-time token display modal after creation with a
 * copy button.
 */

import { LitElement, html, css, nothing } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';

import type { Project } from '../../shared/types.js';
import { apiFetch, extractApiError, parseApiError } from '../../client/api.js';
import { resourceStyles } from './resource-styles.js';
import { DialogKeyboardController } from './dialog-keyboard.js';
import { showToast } from '../../utils/toast.js';
import { copyToClipboard, showCopyFailedToast } from '../../utils/clipboard.js';
import { showConfirm } from './confirm-dialog.js';
import { formatInstantWithZone, formatRelative } from '../../utils/time.js';
import { DisplayZoneController } from '../../utils/display-zone-controller.js';
import {
  TOKEN_EXPIRY_PRESETS,
  formatExpiryPresetLabel,
  getExpiryPresetDurationMs,
  resolvePrefillProject,
  type TokenPrefill,
} from './token-prefill.js';

/** A boundary a token is issued under, or that scopes are listed for. */
export type TokenBoundaryKind = 'project' | 'hub';

export interface AccessToken {
  id: string;
  name: string;
  prefix: string;
  /** Authoritative boundary. Absent on responses from an older hub. */
  boundary?: { kind: TokenBoundaryKind; projectId?: string };
  /** Project-boundary shorthand; omitted for a hub token. */
  projectId?: string;
  /** Descriptive metadata set at creation; never changes afterwards. */
  purpose?: string;
  labels?: Record<string, string>;
  scopes: string[];
  revoked: boolean;
  expiresAt?: string | null;
  lastUsed?: string | null;
  created: string;
}

interface ScopeOption {
  value: string;
  label: string;
  description: string;
  /** Resource type extracted from the scope id (e.g. "agent" from "agent:create"). */
  resource: string;
  /** Whether this scope is an alias that expands to multiple scopes. */
  isAlias: boolean;
  /** For aliases, the list of scopes this alias expands to. */
  expandsTo?: string[];
  /**
   * "flat_role" or "relationship" (ptone/scion#2122). Relationship-eligible
   * scopes (agent:attach, agent:port_access) are checked against the
   * specific target on every later request -- own agents and their
   * descendants, plus (for agent:port_access) agents in projects where the
   * holder's role grants it -- never against a target enumerated at
   * selection time.
   */
  eligibilityKind?: string | undefined;
  /**
   * Present only once eligibility was requested for a selected project.
   * Answers only "may you select this restriction"; never a target list
   * and never widened by anything the browser already holds.
   */
  eligible?: boolean | undefined;
  /** Stable machine reason code, present only when eligible is false. */
  eligibilityReason?: string | undefined;
  /** For an alias, which expanded member scopes are not eligible. */
  ineligibleMembers?: string[] | undefined;
  /** Boundary kinds that may select this scope at creation, when known. */
  allowedBoundaries?: string[] | undefined;
}

/** What the scope picker lists scopes for. */
interface ScopesTarget {
  kind: TokenBoundaryKind;
  /** For a project target; empty or absent means no project chosen yet. */
  projectId?: string;
}

/** Most label rows the create dialog accepts (the server limit). */
export const MAX_TOKEN_LABELS = 8;
/** Most bytes in a purpose (the server limit; the server validates). */
export const MAX_TOKEN_PURPOSE_BYTES = 128;

/**
 * The boundary kind of a token, following the same rules as the CLI:
 * boundary.kind when present, otherwise "project" when an older hub sent
 * only projectId, otherwise "" (unknown, never shown as hub).
 */
export function tokenBoundaryKind(
  token: Pick<AccessToken, 'boundary' | 'projectId'>
): TokenBoundaryKind | '' {
  if (token.boundary?.kind === 'hub' || token.boundary?.kind === 'project') {
    return token.boundary.kind;
  }
  if (token.projectId) return 'project';
  return '';
}

/** Scope cache key: "hub", "project:<id>", or "" for the plain catalog. */
function scopesCacheKey(target: ScopesTarget): string {
  if (target.kind === 'hub') return 'hub';
  return target.projectId ? `project:${target.projectId}` : '';
}

/** One row of the labels editor; empty rows are ignored on submit. */
interface LabelRow {
  key: string;
  value: string;
}

/**
 * Turns the labels editor rows into the request map. Rows with neither key
 * nor value are ignored. Returns an error message for a row with a value
 * but no key, or for a duplicate key (same rule as the CLI --label flag).
 */
export function buildTokenLabels(rows: LabelRow[]): {
  labels: Record<string, string> | undefined;
  error?: string;
} {
  // A Map, so that any key (including "__proto__") is kept as a key.
  const labels = new Map<string, string>();
  for (const row of rows) {
    const key = row.key.trim();
    if (!key && !row.value) continue;
    if (!key) return { labels: undefined, error: 'Each label needs a key' };
    if (labels.has(key)) {
      return { labels: undefined, error: `Duplicate label key "${key}"` };
    }
    labels.set(key, row.value);
  }
  // Object.fromEntries defines own properties, so "__proto__" stays a key.
  return { labels: labels.size > 0 ? Object.fromEntries(labels) : undefined };
}

/** Human-readable text for a MintDenialReason code from the eligibility API. */
const ELIGIBILITY_REASON_LABELS: Record<string, string> = {
  flat_role_insufficient: 'your project role does not include this permission',
  no_relationship_candidacy: 'not eligible under your current project access',
  authority_required: 'your account has no current access that includes this permission',
  unknown_selector: 'unknown scope',
  // Appears per-scope only when at least one other scope in the response
  // was eligible (ptone/scion#2122); a project with zero eligible scopes
  // fails the whole request instead, so this label is never the only
  // signal that the project itself is inaccessible.
  project_access_required:
    'you do not currently have authority for this permission in this project',
};

export function formatEligibilityReason(
  reason?: string,
  boundary: TokenBoundaryKind = 'project'
): string {
  if (!reason) return 'not currently selectable';
  if (reason === 'boundary_not_allowed') {
    return boundary === 'hub'
      ? 'not selectable for a hub token'
      : 'not selectable for a project token';
  }
  return ELIGIBILITY_REASON_LABELS[reason] || reason;
}

/**
 * Badge text for a relationship-eligible scope. agent:port_access also
 * reaches agents in projects where the holder's role grants port access
 * (the built-in project owner and admin roles do).
 */
export function relationshipBadgeText(scope: string): string {
  if (scope === 'agent:port_access') {
    return 'Own agents & descendants, or any agent in the project if your role grants port access — checked per agent';
  }
  return 'Own agents & descendants (with built-in project roles; bindings granting agent.attach also apply) — checked per agent';
}

/**
 * Human-friendly labels for resource type groups in the scope selector.
 */
const RESOURCE_TYPE_LABELS: Record<string, string> = {
  access_constraint: 'Access Constraint',
  agent: 'Agent',
  artifact: 'Artifact',
  broker: 'Broker',
  gcp_service_account: 'GCP Service Account',
  github_trigger: 'GitHub Trigger',
  group: 'Group',
  harness_config: 'Harness Config',
  hub: 'Hub',
  project: 'Project',
  role: 'Role',
  role_binding: 'Role Binding',
  skill: 'Skill',
  template: 'Template',
  test_identity: 'Test Identity',
  trigger: 'Trigger',
  user: 'User',
  webhook_endpoint: 'Webhook Endpoint',
};

/**
 * Fallback scope list used when the dynamic fetch from /api/v1/auth/scopes
 * fails. This is a static, best-effort snapshot for that offline case only:
 * it never carries eligibility (every entry is selectable), so it must not
 * be used to answer "may I select this restriction" -- only the live
 * /api/v1/auth/scopes response does that. The list mirrors every registry
 * selector the server offers (reserved permissions' selectors are not
 * offered), including boundary-restricted ones such as broker:create
 * (hub-boundary tokens only): the live response marks those
 * boundary_not_allowed for a project-scoped token, and the server rejects
 * them on submit.
 */
const FALLBACK_SCOPES: ScopeOption[] = [
  {
    value: 'access_constraint:admin',
    label: 'access_constraint:admin',
    description: 'Administer access constraints (create, update, delete)',
    resource: 'access_constraint',
    isAlias: false,
  },
  {
    value: 'access_constraint:read',
    label: 'access_constraint:read',
    description: 'Read access constraints',
    resource: 'access_constraint',
    isAlias: false,
  },
  {
    value: 'agent:attach',
    label: 'agent:attach',
    description: 'Attach to agent sessions (terminal, exec, env, reset-auth)',
    resource: 'agent',
    isAlias: false,
  },
  {
    value: 'agent:create',
    label: 'agent:create',
    description: 'Create agents',
    resource: 'agent',
    isAlias: false,
  },
  {
    value: 'agent:delete',
    label: 'agent:delete',
    description: 'Delete agents',
    resource: 'agent',
    isAlias: false,
  },
  {
    value: 'agent:lifecycle',
    label: 'agent:lifecycle',
    description: 'Start, stop, suspend, restart, restore, and reincarnate agents',
    resource: 'agent',
    isAlias: false,
  },
  {
    value: 'agent:list',
    label: 'agent:list',
    description: 'List agents in the project',
    resource: 'agent',
    isAlias: false,
  },
  {
    value: 'agent:manage',
    label: 'agent:manage',
    description: 'All agent management operations',
    resource: 'agent',
    isAlias: true,
    expandsTo: [
      'agent:create',
      'agent:delete',
      'agent:lifecycle',
      'agent:list',
      'agent:message',
      'agent:read',
    ],
  },
  {
    value: 'agent:message',
    label: 'agent:message',
    description: 'Send messages to agents',
    resource: 'agent',
    isAlias: false,
  },
  {
    value: 'agent:port_access',
    label: 'agent:port_access',
    description: 'Access agent forwarded ports',
    resource: 'agent',
    isAlias: false,
  },
  {
    value: 'agent:read',
    label: 'agent:read',
    description: 'Read agent status/metadata',
    resource: 'agent',
    isAlias: false,
  },
  {
    value: 'agent:set_message_mode',
    label: 'agent:set_message_mode',
    description: 'Change agent message mode',
    resource: 'agent',
    isAlias: false,
  },
  {
    value: 'agent:stop_all',
    label: 'agent:stop_all',
    description: 'Stop all agents',
    resource: 'agent',
    isAlias: false,
  },
  {
    value: 'agent:update',
    label: 'agent:update',
    description: 'Update agents (metadata, configuration, status, workspace sync)',
    resource: 'agent',
    isAlias: false,
  },
  {
    value: 'artifact:create',
    label: 'artifact:create',
    description: 'Publish artifacts',
    resource: 'artifact',
    isAlias: false,
  },
  {
    value: 'artifact:manage',
    label: 'artifact:manage',
    description: 'Manage artifact grants and share links',
    resource: 'artifact',
    isAlias: false,
  },
  {
    value: 'artifact:read',
    label: 'artifact:read',
    description: 'Read artifacts',
    resource: 'artifact',
    isAlias: false,
  },
  {
    value: 'artifact:request_review',
    label: 'artifact:request_review',
    description: 'Request reviews on artifacts',
    resource: 'artifact',
    isAlias: false,
  },
  {
    value: 'artifact:steward',
    label: 'artifact:steward',
    description:
      'Share and delete artifacts owned by agents in the project (no admin grants, no moves)',
    resource: 'artifact',
    isAlias: false,
  },
  {
    value: 'artifact_app:invoke',
    label: 'artifact_app:invoke',
    description: 'Load bindings and invoke interactive artifact app actions',
    resource: 'artifact',
    isAlias: false,
  },
  {
    value: 'artifact_app:publish',
    label: 'artifact_app:publish',
    description: 'Publish interactive app declarations on HTML artifacts',
    resource: 'artifact',
    isAlias: false,
  },
  {
    value: 'artifact_app:respond',
    label: 'artifact_app:respond',
    description: 'Fetch and respond to interactive artifact app requests',
    resource: 'artifact',
    isAlias: false,
  },
  {
    value: 'broker:create',
    label: 'broker:create',
    description: 'Create brokers',
    resource: 'broker',
    isAlias: false,
  },
  {
    value: 'broker:list',
    label: 'broker:list',
    description: 'List brokers',
    resource: 'broker',
    isAlias: false,
  },
  {
    value: 'broker:read',
    label: 'broker:read',
    description: 'Read brokers',
    resource: 'broker',
    isAlias: false,
  },
  {
    value: 'federation_token:mint',
    label: 'federation_token:mint',
    description:
      'Obtain a short-lived user access credential for yourself to present to a peer hub',
    resource: 'federation_token',
    isAlias: false,
  },
  {
    value: 'gcp_service_account:assign',
    label: 'gcp_service_account:assign',
    description: 'Assign GCP service accounts to agents',
    resource: 'gcp_service_account',
    isAlias: false,
  },
  {
    value: 'gcp_service_account:list',
    label: 'gcp_service_account:list',
    description: 'List GCP service accounts',
    resource: 'gcp_service_account',
    isAlias: false,
  },
  {
    value: 'gcp_service_account:read',
    label: 'gcp_service_account:read',
    description: 'Read GCP service accounts',
    resource: 'gcp_service_account',
    isAlias: false,
  },
  {
    value: 'gcp_service_account:verify',
    label: 'gcp_service_account:verify',
    description: 'Verify GCP service accounts',
    resource: 'gcp_service_account',
    isAlias: false,
  },
  {
    value: 'github_trigger:comment',
    label: 'github_trigger:comment',
    description: 'Post comments on GitHub as the GitHub App through project triggers',
    resource: 'github_trigger',
    isAlias: false,
  },
  {
    value: 'github_trigger:configure',
    label: 'github_trigger:configure',
    description: 'Configure GitHub trigger source settings for a project',
    resource: 'github_trigger',
    isAlias: false,
  },
  {
    value: 'group:addMember',
    label: 'group:addMember',
    description: 'Add group members',
    resource: 'group',
    isAlias: false,
  },
  {
    value: 'group:create',
    label: 'group:create',
    description: 'Create groups',
    resource: 'group',
    isAlias: false,
  },
  {
    value: 'group:delete',
    label: 'group:delete',
    description: 'Delete groups',
    resource: 'group',
    isAlias: false,
  },
  {
    value: 'group:list',
    label: 'group:list',
    description: 'List groups',
    resource: 'group',
    isAlias: false,
  },
  {
    value: 'group:manage',
    label: 'group:manage',
    description: 'All group scopes (convenience alias)',
    resource: 'group',
    isAlias: true,
    expandsTo: [
      'group:addMember',
      'group:create',
      'group:delete',
      'group:list',
      'group:read',
      'group:removeMember',
      'group:update',
    ],
  },
  {
    value: 'group:read',
    label: 'group:read',
    description: 'Read groups',
    resource: 'group',
    isAlias: false,
  },
  {
    value: 'group:removeMember',
    label: 'group:removeMember',
    description: 'Remove group members',
    resource: 'group',
    isAlias: false,
  },
  {
    value: 'group:update',
    label: 'group:update',
    description: 'Update groups',
    resource: 'group',
    isAlias: false,
  },
  {
    value: 'harness_config:create',
    label: 'harness_config:create',
    description: 'Create harness configs',
    resource: 'harness_config',
    isAlias: false,
  },
  {
    value: 'harness_config:delete',
    label: 'harness_config:delete',
    description: 'Delete harness configs',
    resource: 'harness_config',
    isAlias: false,
  },
  {
    value: 'harness_config:list',
    label: 'harness_config:list',
    description: 'List harness configs',
    resource: 'harness_config',
    isAlias: false,
  },
  {
    value: 'harness_config:manage',
    label: 'harness_config:manage',
    description: 'All harness_config scopes (convenience alias)',
    resource: 'harness_config',
    isAlias: true,
    expandsTo: [
      'harness_config:create',
      'harness_config:delete',
      'harness_config:list',
      'harness_config:read',
      'harness_config:update',
    ],
  },
  {
    value: 'harness_config:read',
    label: 'harness_config:read',
    description: 'Read harness configs',
    resource: 'harness_config',
    isAlias: false,
  },
  {
    value: 'harness_config:update',
    label: 'harness_config:update',
    description: 'Update harness configs',
    resource: 'harness_config',
    isAlias: false,
  },
  {
    value: 'hub_config:read',
    label: 'hub_config:read',
    description: 'Read server configuration',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_config:update',
    label: 'hub_config:update',
    description: 'Update server configuration',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_experiments:update',
    label: 'hub_experiments:update',
    description: 'Read and update hub-wide experiment overrides',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_lifecycle_hooks:read',
    label: 'hub_lifecycle_hooks:read',
    description: 'Read lifecycle hooks',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_lifecycle_hooks:update',
    label: 'hub_lifecycle_hooks:update',
    description: 'Update lifecycle hooks',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_messaging:update',
    label: 'hub_messaging:update',
    description: 'Update messaging switches',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_project_defaults:read',
    label: 'hub_project_defaults:read',
    description: 'Read project defaults',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_project_defaults:update',
    label: 'hub_project_defaults:update',
    description: 'Update project defaults',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_settings:update',
    label: 'hub_settings:update',
    description: 'Update hub settings',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_scheduler:read',
    label: 'hub_scheduler:read',
    description: 'Read scheduler',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_health:read',
    label: 'hub_health:read',
    description: 'Read health summary',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_validate:execute',
    label: 'hub_validate:execute',
    description: 'Validate resources',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_allow_list:read',
    label: 'hub_allow_list:read',
    description: 'Read allow list',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_allow_list:update',
    label: 'hub_allow_list:update',
    description: 'Update allow list',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'test_identity:issue',
    label: 'test_identity:issue',
    description:
      'Issue short-lived synthetic member or viewer test identities (only when the hub runs with --test-mode=member or above)',
    resource: 'test_identity',
    isAlias: false,
  },
  {
    value: 'test_identity:issue_admin',
    label: 'test_identity:issue_admin',
    description:
      'Issue short-lived test identities holding an expiring hub-admin role (only on hubs started with --test-mode=admin or above); held only by super-admin',
    resource: 'test_identity',
    isAlias: false,
  },
  {
    value: 'test_identity:issue_super_admin',
    label: 'test_identity:issue_super_admin',
    description:
      'Issue short-lived test identities holding an expiring super-admin role (only on hubs started with --test-mode=super-admin); held only by super-admin',
    resource: 'test_identity',
    isAlias: false,
  },
  {
    value: 'hub_integrations:read',
    label: 'hub_integrations:read',
    description: 'Read integrations',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_integrations:update',
    label: 'hub_integrations:update',
    description:
      'Update integration settings and restart integrations (install, update and credential settings need an interactive session)',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_teams_manifest:read',
    label: 'hub_teams_manifest:read',
    description: 'Read teams manifest',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_diagnostics:read',
    label: 'hub_diagnostics:read',
    description: 'Read diagnostics and logs',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_metrics:read',
    label: 'hub_metrics:read',
    description: 'Read metrics dashboard',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_audit:read',
    label: 'hub_audit:read',
    description: 'Explain authorization decisions for other principals and read effective access',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_github_app:read',
    label: 'hub_github_app:read',
    description: 'Read GitHub app configuration',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_github_app:update',
    label: 'hub_github_app:update',
    description:
      'Manage GitHub App installations, discover and sync permissions (configuration updates need an interactive session)',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_jira:read',
    label: 'hub_jira:read',
    description: 'Read Jira Cloud site configuration and readiness',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'hub_scim:read',
    label: 'hub_scim:read',
    description:
      'Read SCIM 2.0 provisioning configuration and bearer token metadata (super-admin only)',
    resource: 'hub',
    isAlias: false,
  },
  {
    value: 'inbox:read',
    label: 'inbox:read',
    description: 'Read your own inbox, notifications and direct messages',
    resource: 'inbox',
    isAlias: false,
  },
  {
    value: 'inbox:write',
    label: 'inbox:write',
    description: 'Send, change and remove your own inbox items and direct messages',
    resource: 'inbox',
    isAlias: false,
  },
  {
    value: 'project:chat_post',
    label: 'project:chat_post',
    description:
      "Keep project.chat_post on the token so it can grant roles that include it, such as project-member. It does not post: a token posts in a project's chat threads with inbox:write, and project.chat_post is checked on the account (project owner/admin/member, hub admin)",
    resource: 'project',
    isAlias: false,
  },
  {
    value: 'project:clone',
    label: 'project:clone',
    description: 'Clone projects',
    resource: 'project',
    isAlias: false,
  },
  {
    value: 'project:export',
    label: 'project:export',
    description: 'Export projects as portable template bundles',
    resource: 'project',
    isAlias: false,
  },
  {
    value: 'project:import',
    label: 'project:import',
    description: 'Import portable project template bundles',
    resource: 'project',
    isAlias: false,
  },
  {
    value: 'project:create',
    label: 'project:create',
    description:
      'Create projects: project create, project register, and the new project of a clone',
    resource: 'project',
    isAlias: false,
  },
  {
    value: 'project:list',
    label: 'project:list',
    description: 'List projects',
    resource: 'project',
    isAlias: false,
  },
  {
    value: 'project:manage',
    label: 'project:manage',
    description:
      'Manage project administration (RS1 membership operations). Not a read/write alias: it does not include project:read or project:list',
    resource: 'project',
    isAlias: false,
  },
  {
    value: 'project:read',
    label: 'project:read',
    description: 'Read project metadata',
    resource: 'project',
    isAlias: false,
  },
  {
    value: 'project:secret_read',
    label: 'project:secret_read',
    description:
      'Read project secret values through agents at runtime; required for the full agent role',
    resource: 'project',
    isAlias: false,
  },
  {
    value: 'project:update',
    label: 'project:update',
    description: 'Update projects',
    resource: 'project',
    isAlias: false,
  },
  {
    value: 'role:read',
    label: 'role:read',
    description: 'Read role definitions',
    resource: 'role',
    isAlias: false,
  },
  {
    value: 'role_binding:read',
    label: 'role_binding:read',
    description: 'Read role bindings',
    resource: 'role_binding',
    isAlias: false,
  },
  {
    value: 'role:create',
    label: 'role:create',
    description: 'Create custom role definitions',
    resource: 'role',
    isAlias: false,
  },
  {
    value: 'role:update',
    label: 'role:update',
    description: 'Update custom role definitions',
    resource: 'role',
    isAlias: false,
  },
  {
    value: 'role:delete',
    label: 'role:delete',
    description: 'Delete custom role definitions',
    resource: 'role',
    isAlias: false,
  },
  {
    value: 'role_binding:create',
    label: 'role_binding:create',
    description: 'Create role bindings',
    resource: 'role_binding',
    isAlias: false,
  },
  {
    value: 'role_binding:delete',
    label: 'role_binding:delete',
    description: 'Delete role bindings',
    resource: 'role_binding',
    isAlias: false,
  },
  {
    value: 'project:set_messaging_policy',
    label: 'project:set_messaging_policy',
    description: 'Set project cross-project messaging policy (owner/admin only)',
    resource: 'project',
    isAlias: false,
  },
  {
    value: 'project:manage_message_policies',
    label: 'project:manage_message_policies',
    description:
      "Create, update, delete, dry-run test, and inspect decisions for a project's message policies (project owner/admin or hub admin)",
    resource: 'project',
    isAlias: false,
  },
  {
    value: 'project:read_message_policies',
    label: 'project:read_message_policies',
    description: "List and read a project's message policies and surface coverage",
    resource: 'project',
    isAlias: false,
  },
  {
    value: 'project:test_message_policies',
    label: 'project:test_message_policies',
    description:
      'Evaluate stored or inline project message policies against synthetic samples without storing results',
    resource: 'project',
    isAlias: false,
  },
  {
    value: 'project:manage_system_one_instances',
    label: 'project:manage_system_one_instances',
    description:
      "Manage a project's System One provider instance allowlist (project owner/admin or hub admin)",
    resource: 'project',
    isAlias: false,
  },
  {
    value: 'project_trajectory:read',
    label: 'project_trajectory:read',
    description:
      'List and download unredacted Track 2 agent trajectory segments and converted ATIF sessions for a project (audit-logged; project owner/admin or hub admin)',
    resource: 'project',
    isAlias: false,
  },
  {
    value: 'system_one:evaluate',
    label: 'system_one:evaluate',
    description:
      "Run standalone System One evaluations against an opted-in project's hub-credentialed instances",
    resource: 'project',
    isAlias: false,
  },
  {
    value: 'quota:create',
    label: 'quota:create',
    description: 'Create limit definitions and entitlement bindings',
    resource: 'quota',
    isAlias: false,
  },
  {
    value: 'quota:delete',
    label: 'quota:delete',
    description: 'Delete limit definitions and entitlement bindings',
    resource: 'quota',
    isAlias: false,
  },
  {
    value: 'quota:read',
    label: 'quota:read',
    description: 'Read limit definitions, entitlements, and usage',
    resource: 'quota',
    isAlias: false,
  },
  {
    value: 'quota:update',
    label: 'quota:update',
    description: 'Update limit definitions, entitlement bindings and broker settings',
    resource: 'quota',
    isAlias: false,
  },
  {
    value: 'scheduled_event:create',
    label: 'scheduled_event:create',
    description: 'Create scheduled events and schedules',
    resource: 'scheduled_event',
    isAlias: false,
  },
  {
    value: 'scheduled_event:delete',
    label: 'scheduled_event:delete',
    description: 'Cancel scheduled events and delete schedules',
    resource: 'scheduled_event',
    isAlias: false,
  },
  {
    value: 'scheduled_event:list',
    label: 'scheduled_event:list',
    description: 'List scheduled events and schedules',
    resource: 'scheduled_event',
    isAlias: false,
  },
  {
    value: 'scheduled_event:read',
    label: 'scheduled_event:read',
    description: 'Read scheduled events, schedules and schedule history',
    resource: 'scheduled_event',
    isAlias: false,
  },
  {
    value: 'scheduled_event:update',
    label: 'scheduled_event:update',
    description: 'Update, pause and resume schedules',
    resource: 'scheduled_event',
    isAlias: false,
  },
  {
    value: 'skill:create',
    label: 'skill:create',
    description: 'Create skills',
    resource: 'skill',
    isAlias: false,
  },
  {
    value: 'skill:create_global',
    label: 'skill:create_global',
    description: 'Create skills in the global (hub) catalog',
    resource: 'skill',
    isAlias: false,
  },
  {
    value: 'skill:delete',
    label: 'skill:delete',
    description: 'Delete skills',
    resource: 'skill',
    isAlias: false,
  },
  {
    value: 'skill:delete_global',
    label: 'skill:delete_global',
    description: 'Delete skills from the global (hub) catalog',
    resource: 'skill',
    isAlias: false,
  },
  {
    value: 'skill:list',
    label: 'skill:list',
    description: 'List skills',
    resource: 'skill',
    isAlias: false,
  },
  {
    value: 'skill:manage',
    label: 'skill:manage',
    description: 'All skill scopes (convenience alias)',
    resource: 'skill',
    isAlias: true,
    expandsTo: [
      'skill:create',
      'skill:delete',
      'skill:list',
      'skill:read',
      'skill:register',
      'skill:update',
    ],
  },
  {
    value: 'skill:read',
    label: 'skill:read',
    description: 'Read skills',
    resource: 'skill',
    isAlias: false,
  },
  {
    value: 'skill:register',
    label: 'skill:register',
    description: 'Register skills in registries',
    resource: 'skill',
    isAlias: false,
  },
  {
    value: 'skill:update',
    label: 'skill:update',
    description: 'Update skills',
    resource: 'skill',
    isAlias: false,
  },
  {
    value: 'skill:update_global',
    label: 'skill:update_global',
    description: 'Update skills in the global (hub) catalog',
    resource: 'skill',
    isAlias: false,
  },
  {
    value: 'template:create',
    label: 'template:create',
    description: 'Create templates',
    resource: 'template',
    isAlias: false,
  },
  {
    value: 'template:create_global',
    label: 'template:create_global',
    description: 'Create templates in the global (hub) catalog',
    resource: 'template',
    isAlias: false,
  },
  {
    value: 'template:delete',
    label: 'template:delete',
    description: 'Delete templates',
    resource: 'template',
    isAlias: false,
  },
  {
    value: 'template:delete_global',
    label: 'template:delete_global',
    description: 'Delete templates from the global (hub) catalog',
    resource: 'template',
    isAlias: false,
  },
  {
    value: 'template:list',
    label: 'template:list',
    description: 'List templates',
    resource: 'template',
    isAlias: false,
  },
  {
    value: 'template:manage',
    label: 'template:manage',
    description: 'All template scopes (convenience alias)',
    resource: 'template',
    isAlias: true,
    expandsTo: [
      'template:create',
      'template:delete',
      'template:list',
      'template:read',
      'template:update',
    ],
  },
  {
    value: 'template:read',
    label: 'template:read',
    description: 'Read templates',
    resource: 'template',
    isAlias: false,
  },
  {
    value: 'template:update',
    label: 'template:update',
    description: 'Update templates',
    resource: 'template',
    isAlias: false,
  },
  {
    value: 'template:update_global',
    label: 'template:update_global',
    description: 'Update templates in the global (hub) catalog',
    resource: 'template',
    isAlias: false,
  },
  {
    value: 'trigger:create',
    label: 'trigger:create',
    description: 'Create triggers',
    resource: 'trigger',
    isAlias: false,
  },
  {
    value: 'trigger:delete',
    label: 'trigger:delete',
    description: 'Delete triggers',
    resource: 'trigger',
    isAlias: false,
  },
  {
    value: 'trigger:list',
    label: 'trigger:list',
    description: 'List triggers and trigger events',
    resource: 'trigger',
    isAlias: false,
  },
  {
    value: 'trigger:react_as_agent',
    label: 'trigger:react_as_agent',
    description: 'React to conversation messages as the addressed agent through project triggers',
    resource: 'trigger',
    isAlias: false,
  },
  {
    value: 'trigger:chat_manage',
    label: 'trigger:chat_manage',
    description: 'Enable or disable project-level chat trigger sources',
    resource: 'trigger',
    isAlias: false,
  },
  {
    value: 'trigger:read',
    label: 'trigger:read',
    description: 'Read triggers, trigger history and trigger events',
    resource: 'trigger',
    isAlias: false,
  },
  {
    value: 'trigger:update',
    label: 'trigger:update',
    description: 'Update, pause and resume triggers',
    resource: 'trigger',
    isAlias: false,
  },
  {
    value: 'user:invite',
    label: 'user:invite',
    description: 'Invite users',
    resource: 'user',
    isAlias: false,
  },
  {
    value: 'user:read',
    label: 'user:read',
    description: 'Read users',
    resource: 'user',
    isAlias: false,
  },
  {
    value: 'user:list',
    label: 'user:list',
    description: 'List users',
    resource: 'user',
    isAlias: false,
  },
  {
    value: 'user:update',
    label: 'user:update',
    description: 'Update the display name and preferences of other users',
    resource: 'user',
    isAlias: false,
  },
  {
    value: 'user:suspend',
    label: 'user:suspend',
    description: 'Suspend or reactivate users',
    resource: 'user',
    isAlias: false,
  },
  {
    value: 'user:promote',
    label: 'user:promote',
    description: 'Change other users between the member and viewer roles',
    resource: 'user',
    isAlias: false,
  },
  {
    value: 'user:delete',
    label: 'user:delete',
    description: 'Delete users',
    resource: 'user',
    isAlias: false,
  },
  {
    value: 'user_skill_injection:update',
    label: 'user_skill_injection:update',
    description: 'Change the skills injected into your own agents',
    resource: 'user_skill_injection',
    isAlias: false,
  },
  {
    value: 'webhook_endpoint:create',
    label: 'webhook_endpoint:create',
    description: 'Create webhook endpoints',
    resource: 'webhook_endpoint',
    isAlias: false,
  },
  {
    value: 'webhook_endpoint:delete',
    label: 'webhook_endpoint:delete',
    description: 'Delete webhook endpoints',
    resource: 'webhook_endpoint',
    isAlias: false,
  },
  {
    value: 'webhook_endpoint:list',
    label: 'webhook_endpoint:list',
    description: 'List webhook endpoints',
    resource: 'webhook_endpoint',
    isAlias: false,
  },
  {
    value: 'webhook_endpoint:read',
    label: 'webhook_endpoint:read',
    description: 'Read webhook endpoints',
    resource: 'webhook_endpoint',
    isAlias: false,
  },
  {
    value: 'webhook_endpoint:send',
    label: 'webhook_endpoint:send',
    description: 'Send events to hub-token webhook endpoints',
    resource: 'webhook_endpoint',
    isAlias: false,
  },
  {
    value: 'webhook_endpoint:update',
    label: 'webhook_endpoint:update',
    description: 'Update webhook endpoints',
    resource: 'webhook_endpoint',
    isAlias: false,
  },
];

/** Groups scope options by resource type, preserving order. Returns [resourceType, scopes][] */
function groupScopesByResource(scopes: ScopeOption[]): [string, ScopeOption[]][] {
  const groups = new Map<string, ScopeOption[]>();
  for (const scope of scopes) {
    const key = scope.resource;
    if (!groups.has(key)) {
      groups.set(key, []);
    }
    groups.get(key)!.push(scope);
  }
  return Array.from(groups.entries());
}

/**
 * The catalog without the scopes a token of this boundary may not select,
 * for a hub that cannot answer boundary eligibility or when the eligibility
 * request fails. Returns a new list; the cached catalog is not changed so
 * the other boundary can still filter from it. A scope with no
 * allowedBoundaries (e.g. the offline fallback list) is kept; an alias is
 * kept only when none of its members was removed.
 */
function filterScopesForBoundary(scopes: ScopeOption[], kind: TokenBoundaryKind): ScopeOption[] {
  const removed = new Set(
    scopes
      .filter((s) => !s.isAlias && s.allowedBoundaries && !s.allowedBoundaries.includes(kind))
      .map((s) => s.value)
  );
  return scopes.filter((s) => {
    if (removed.has(s.value)) return false;
    if (s.isAlias) return !(s.expandsTo ?? []).some((m) => removed.has(m));
    return true;
  });
}

@customElement('scion-token-list')
export class ScionTokenList extends LitElement {
  readonly _dialogKeyboard = new DialogKeyboardController(this);
  /** Re-renders absolute times when the display timezone changes. */
  readonly _zone = new DisplayZoneController(this);

  /** True when the current browser session is in "View as member" mode. */
  @property({ type: Boolean })
  viewAsMember = false;

  /** Optional URL prefill payload passed from the profile-tokens page. */
  @property({ attribute: false })
  prefill: TokenPrefill | null = null;

  private appliedPrefill: TokenPrefill | null = null;
  private dataLoaded = false;
  private prefillApplySeq = 0;

  @state() private loading = true;
  @state() private tokens: AccessToken[] = [];
  @state() private projects: Project[] = [];
  @state() private error: string | null = null;
  @state() private availableScopes: ScopeOption[] = [...FALLBACK_SCOPES];
  /** Cached scope responses, keyed by scopesCacheKey(). */
  private scopesCache: Map<string, ScopeOption[]> = new Map();
  /**
   * Monotonic counter guarding against out-of-order responses: each
   * loadScopes() call captures the value at its start and checks it again
   * after every await, so a slower, older request cannot overwrite the
   * state a newer one already applied.
   */
  private scopesRequestSeq = 0;
  /**
   * Set to the cache key of the target whose eligibility fetch failed (403,
   * or any other non-OK/network failure), so the picker can say so instead
   * of silently showing a different target's eligibility. Cleared on any
   * successful fetch. Compared against the current target's key at render
   * time, so switching away from the failed target hides the message
   * without an explicit reset.
   */
  @state() private scopesErrorKey: string | null = null;
  /**
   * Set to "hub" when the hub answered unsupported_boundary (it predates
   * hub eligibility): the picker then shows the catalog filtered by each
   * scope's allowed boundaries, with a notice.
   */
  @state() private scopesUnsupportedKey: string | null = null;

  // Create dialog
  @state() private createDialogOpen = false;
  @state() private createName = '';
  @state() private createBoundaryKind: TokenBoundaryKind = 'project';
  @state() private createProjectId = '';
  @state() private createScopes: Set<string> = new Set();
  @state() private createExpiry = '90';
  @state() private createPurpose = '';
  @state() private createLabels: LabelRow[] = [];
  @state() private createLoading = false;
  @state() private createError: string | null = null;
  @state() private prefilledFromLink = false;
  @state() private prefillDrops: string[] = [];
  @state() private prefillScopesLoading = false;

  /** Search filter for the scope selector. */
  @state() private scopeFilter = '';
  /** Tracks which resource type groups are collapsed in the scope selector. */
  @state() private collapsedGroups: Set<string> = new Set();

  // Token reveal dialog (shown once after creation)
  @state() private revealDialogOpen = false;
  @state() private revealToken = '';
  @state() private revealCopied = false;

  // Action loading
  @state() private actionLoadingId: string | null = null;

  static override styles = [
    resourceStyles,
    css`
      .scope-badge {
        display: inline-flex;
        align-items: center;
        padding: 0.125rem 0.5rem;
        border-radius: 9999px;
        font-size: 0.6875rem;
        font-weight: 500;
        font-family: var(--scion-font-mono, monospace);
        background: var(--sl-color-primary-100, #dbeafe);
        color: var(--sl-color-primary-700, #1d4ed8);
      }

      .scopes-cell {
        display: flex;
        flex-wrap: wrap;
        gap: 0.25rem;
      }

      .status-revoked {
        display: inline-flex;
        align-items: center;
        padding: 0.125rem 0.5rem;
        border-radius: 9999px;
        font-size: 0.6875rem;
        font-weight: 500;
        background: var(--sl-color-danger-100, #fee2e2);
        color: var(--sl-color-danger-700, #b91c1c);
      }

      .status-expired {
        display: inline-flex;
        align-items: center;
        padding: 0.125rem 0.5rem;
        border-radius: 9999px;
        font-size: 0.6875rem;
        font-weight: 500;
        background: var(--sl-color-warning-100, #fef3c7);
        color: var(--sl-color-warning-700, #b45309);
      }

      .status-active {
        display: inline-flex;
        align-items: center;
        padding: 0.125rem 0.5rem;
        border-radius: 9999px;
        font-size: 0.6875rem;
        font-weight: 500;
        background: var(--sl-color-success-100, #dcfce7);
        color: var(--sl-color-success-700, #15803d);
      }

      .token-reveal {
        display: flex;
        flex-direction: column;
        gap: 1rem;
      }

      .token-value {
        font-family: var(--scion-font-mono, monospace);
        font-size: 0.8125rem;
        background: var(--scion-bg-subtle, #f1f5f9);
        padding: 0.75rem 1rem;
        border-radius: var(--scion-radius, 0.5rem);
        border: 1px solid var(--scion-border, #e2e8f0);
        word-break: break-all;
        user-select: all;
      }

      .token-copy-row {
        display: flex;
        gap: 0.5rem;
        align-items: center;
      }

      .token-copy-row sl-button {
        flex-shrink: 0;
      }

      .scope-selector {
        max-height: 360px;
        overflow-y: auto;
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: var(--scion-radius, 0.5rem);
      }

      .scope-search {
        position: sticky;
        top: 0;
        z-index: 1;
        padding: 0.5rem;
        background: var(--scion-surface, #ffffff);
        border-bottom: 1px solid var(--scion-border, #e2e8f0);
      }

      .scope-group {
        border-bottom: 1px solid var(--scion-border, #e2e8f0);
      }

      .scope-group:last-child {
        border-bottom: none;
      }

      .scope-group-header {
        display: flex;
        align-items: center;
        gap: 0.5rem;
        padding: 0.5rem 0.75rem;
        cursor: pointer;
        user-select: none;
        background: var(--scion-bg-subtle, #f8fafc);
        font-size: 0.75rem;
        font-weight: 600;
        text-transform: uppercase;
        letter-spacing: 0.03em;
        color: var(--scion-text-muted, #64748b);
        transition: background 0.15s ease;
      }

      .scope-group-header:hover {
        background: var(--scion-bg-subtle, #f1f5f9);
      }

      .scope-group-header sl-icon {
        font-size: 0.75rem;
        transition: transform 0.15s ease;
      }

      .scope-group-header sl-icon.collapsed {
        transform: rotate(-90deg);
      }

      .scope-group-header .scope-group-count {
        margin-left: auto;
        font-size: 0.6875rem;
        font-weight: 400;
        color: var(--scion-text-muted, #94a3b8);
      }

      .scope-group-items {
        padding: 0.25rem 0;
      }

      .scope-checkboxes {
        display: grid;
        grid-template-columns: 1fr 1fr;
        gap: 0.25rem;
        padding: 0 0.5rem;
      }

      @media (max-width: 640px) {
        .scope-checkboxes {
          grid-template-columns: 1fr;
        }
      }

      .scope-checkbox-item {
        display: flex;
        align-items: flex-start;
        gap: 0.375rem;
        padding: 0.25rem 0.25rem;
        border-radius: var(--scion-radius-sm);
      }

      .scope-checkbox-item:hover {
        background: var(--scion-bg-subtle, #f8fafc);
      }

      .scope-checkbox-item sl-checkbox {
        --sl-spacing-x-small: 0;
      }

      .scope-checkbox-label {
        font-size: 0.8125rem;
        font-family: var(--scion-font-mono, monospace);
        color: var(--scion-text, #1e293b);
      }

      .scope-checkbox-desc {
        font-size: 0.6875rem;
        color: var(--scion-text-muted, #64748b);
        font-family: inherit;
      }

      .scope-alias-item {
        background: var(--sl-color-primary-50, #eff6ff);
        border: 1px solid var(--sl-color-primary-200, #bfdbfe);
        border-radius: calc(var(--scion-radius) * 0.75);
        margin: 0.25rem 0.5rem;
        padding: 0.375rem 0.5rem;
      }

      .scope-alias-badge {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
        font-size: 0.625rem;
        font-weight: 600;
        text-transform: uppercase;
        letter-spacing: 0.03em;
        color: var(--sl-color-primary-600, #2563eb);
        margin-top: 0.125rem;
      }

      .scope-relationship-badge {
        display: inline-block;
        margin-left: 0.375rem;
        font-size: 0.625rem;
        font-weight: 500;
        color: var(--scion-text-muted, #64748b);
        font-family: inherit;
      }

      .scope-ineligible-reason {
        font-size: 0.6875rem;
        color: var(--sl-color-danger-600, #dc2626);
        font-family: inherit;
      }

      sl-checkbox[disabled] .scope-checkbox-label {
        color: var(--scion-text-muted, #94a3b8);
      }

      .scope-selected-count {
        font-size: 0.75rem;
        color: var(--scion-text-muted, #64748b);
        margin-top: 0.25rem;
      }

      .scope-no-results {
        padding: 1rem;
        text-align: center;
        color: var(--scion-text-muted, #64748b);
        font-size: 0.8125rem;
      }

      .field-label {
        font-size: 0.875rem;
        font-weight: 500;
        color: var(--scion-text, #1e293b);
        margin-bottom: 0.375rem;
      }

      .project-name {
        font-size: 0.8125rem;
        color: var(--scion-text-muted, #64748b);
      }

      tr.revoked td {
        opacity: 0.6;
      }

      .boundary-hub {
        display: inline-flex;
        align-items: center;
        padding: 0.125rem 0.5rem;
        border-radius: 9999px;
        font-size: 0.6875rem;
        font-weight: 500;
        background: var(--sl-color-neutral-100, #f1f5f9);
        color: var(--sl-color-neutral-700, #334155);
      }

      .token-purpose {
        font-size: 0.75rem;
        color: var(--scion-text-muted, #64748b);
      }

      .token-labels {
        display: flex;
        flex-wrap: wrap;
        gap: 0.25rem;
        margin-top: 0.125rem;
      }

      .label-chip {
        display: inline-flex;
        align-items: center;
        padding: 0 0.375rem;
        border-radius: var(--scion-radius-sm);
        font-size: 0.6875rem;
        font-family: var(--scion-font-mono, monospace);
        background: var(--scion-bg-subtle, #f1f5f9);
        color: var(--scion-text-muted, #64748b);
        border: 1px solid var(--scion-border, #e2e8f0);
      }

      .label-row {
        display: grid;
        grid-template-columns: 1fr 1fr auto;
        gap: 0.375rem;
        align-items: center;
        margin-bottom: 0.375rem;
      }

      .prefill-review-summary {
        display: flex;
        flex-direction: column;
        gap: 0.625rem;
        padding: 0.875rem 1rem;
        background: var(--scion-bg-subtle);
        border: 1px solid var(--scion-border);
        border-radius: var(--scion-radius);
      }

      .prefill-review-summary:focus {
        outline: 2px solid var(--sl-color-primary-500);
        outline-offset: 2px;
      }

      .prefill-review-title {
        font-size: 0.8125rem;
        font-weight: 700;
        text-transform: uppercase;
        letter-spacing: 0.03em;
        color: var(--scion-text);
      }

      .prefill-review-row {
        display: flex;
        flex-direction: column;
        gap: 0.25rem;
      }

      .prefill-review-label {
        font-size: 0.75rem;
        font-weight: 600;
        color: var(--scion-text-muted);
      }

      .prefill-review-value {
        font-size: 0.875rem;
        color: var(--scion-text);
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.375rem;
      }

      .prefill-summary-hub-badge {
        display: inline-flex;
        align-items: center;
        gap: 0.375rem;
        padding: 0.1875rem 0.625rem;
        border-radius: var(--scion-radius-sm);
        font-size: 0.8125rem;
        font-weight: 600;
        background: var(--sl-color-warning-100);
        color: var(--sl-color-warning-800);
        border: 1px solid var(--sl-color-warning-300);
      }

      .prefill-summary-expiry-callout {
        display: inline-flex;
        align-items: center;
        padding: 0.125rem 0.5rem;
        border-radius: var(--scion-radius-sm);
        font-size: 0.75rem;
        font-weight: 600;
        background: var(--sl-color-warning-100);
        color: var(--sl-color-warning-800);
      }

      .prefill-summary-scopes {
        display: flex;
        flex-direction: column;
        gap: 0.25rem;
      }

      .prefill-summary-scope-item {
        display: flex;
        flex-wrap: wrap;
        align-items: center;
        gap: 0.375rem;
      }

      .prefill-alias-expansion {
        font-size: 0.75rem;
        font-family: var(--scion-font-mono);
        color: var(--scion-text-muted);
      }

      .prefill-drops-list {
        margin: 0.375rem 0 0 0;
        padding-left: 1.25rem;
        font-size: 0.8125rem;
      }
    `,
  ];

  override connectedCallback(): void {
    super.connectedCallback();
    void this.loadScopes({ kind: 'project' });
    void this.loadData();
  }

  override updated(changedProperties: Map<string, unknown>): void {
    super.updated(changedProperties);
    if (
      changedProperties.has('prefill') &&
      this.prefill &&
      this.prefill !== this.appliedPrefill &&
      this.dataLoaded &&
      !this.error
    ) {
      void this.applyPrefill(this.prefill);
    }
  }

  /** The target the create dialog currently lists scopes for. */
  private currentScopesTarget(): ScopesTarget {
    return this.createBoundaryKind === 'hub'
      ? { kind: 'hub' }
      : { kind: 'project', projectId: this.createProjectId };
  }

  /**
   * Fetch scopes from /api/v1/auth/scopes and cache the result per target.
   * For a hub target (?boundary=hub) or a chosen project (?projectId=),
   * each entry additionally carries mint eligibility for that boundary --
   * computed fresh by the server for the current user, never inferred or
   * cached across targets. A project target with no project yet gets the
   * plain catalog. Falls back to the hardcoded FALLBACK_SCOPES list (with
   * no eligibility at all) on failure.
   *
   * Guards against two races when the user switches targets quickly:
   * responses are matched against a monotonic sequence number so a slower,
   * older request cannot overwrite state a newer one already applied, and
   * a non-OK response never leaves a DIFFERENT target's eligibility on
   * screen -- it falls back to the plain catalog (no eligibility) and
   * records which target failed, for an inline message.
   *
   * A hub that predates hub eligibility answers unsupported_boundary; the
   * picker then shows the catalog without the scopes a hub token may not
   * select, and the server still checks every scope on create.
   *
   * Scopes are enriched with `resource` (for grouping) and `isAlias` fields.
   * Aliases are listed first within their resource group for visual separation.
   */
  private async loadScopes(target: ScopesTarget): Promise<{
    status: 'ok' | 'superseded' | 'forbidden' | 'unsupported' | 'error';
    scopes?: ScopeOption[];
  }> {
    const seq = ++this.scopesRequestSeq;
    const cacheKey = scopesCacheKey(target);
    const cached = this.scopesCache.get(cacheKey);
    if (cached) {
      this.availableScopes = cached;
      this.scopesErrorKey = null;
      this.scopesUnsupportedKey = null;
      return { status: 'ok', scopes: cached };
    }
    try {
      let url = '/api/v1/auth/scopes';
      if (target.kind === 'hub') {
        url = '/api/v1/auth/scopes?boundary=hub';
      } else if (target.projectId) {
        url = `/api/v1/auth/scopes?projectId=${encodeURIComponent(target.projectId)}`;
      }
      const res = await apiFetch(url);
      if (seq !== this.scopesRequestSeq) return { status: 'superseded' }; // superseded by a newer request
      if (!res.ok) {
        const catalog = this.scopesCache.get('') ?? [...FALLBACK_SCOPES];
        if (target.kind === 'hub' && res.status === 400) {
          const info = await parseApiError(res, '');
          if (seq !== this.scopesRequestSeq) return { status: 'superseded' }; // superseded while parsing
          if (info.code === 'unsupported_boundary') {
            this.availableScopes = filterScopesForBoundary(catalog, 'hub');
            this.scopesErrorKey = null;
            this.scopesUnsupportedKey = cacheKey;
            return { status: 'unsupported' };
          }
        }
        // Never keep a different target's eligibility on screen: fall
        // back to the plain catalog (server enforcement still applies
        // regardless of what this picker shows) and surface the failure --
        // only when a boundary was requested; the parameterless catalog
        // call has nothing to blame. Leave out the scopes a token of the
        // target's boundary may not select, as on the path above; the
        // cached catalog itself stays unfiltered.
        this.availableScopes = filterScopesForBoundary(catalog, target.kind);
        this.scopesUnsupportedKey = null;
        if (cacheKey) this.scopesErrorKey = cacheKey;
        return { status: res.status === 403 ? 'forbidden' : 'error' };
      }
      const data = (await res.json()) as {
        scopes?: Array<{
          id: string;
          resource: string;
          action: string;
          description: string;
          allowedBoundaries?: string[];
          eligibilityKind?: string;
          eligibility?: { eligible: boolean; reason?: string };
        }>;
        aliases?: Array<{
          id: string;
          description: string;
          expands_to: string[];
          eligibility?: { eligible: boolean; ineligibleMembers?: string[] };
        }>;
      };
      if (seq !== this.scopesRequestSeq) return { status: 'superseded' }; // superseded while parsing
      const scopes: ScopeOption[] = [];
      for (const s of data.scopes || []) {
        scopes.push({
          value: s.id,
          label: s.id,
          description: s.description,
          resource: s.resource,
          isAlias: false,
          allowedBoundaries: s.allowedBoundaries,
          eligibilityKind: s.eligibilityKind,
          eligible: s.eligibility?.eligible,
          eligibilityReason: s.eligibility?.reason,
        });
      }
      for (const a of data.aliases || []) {
        // Extract resource from the alias id (e.g. "agent:manage" -> "agent")
        const resource = a.id.split(':')[0];
        scopes.push({
          value: a.id,
          label: a.id,
          description: a.description,
          resource,
          isAlias: true,
          expandsTo: a.expands_to,
          eligible: a.eligibility?.eligible,
          ineligibleMembers: a.eligibility?.ineligibleMembers,
        });
      }
      // Sort: aliases first within each resource, then alphabetically
      scopes.sort((a, b) => {
        if (a.resource !== b.resource) return a.resource.localeCompare(b.resource);
        // Aliases before individual scopes within a group
        if (a.isAlias !== b.isAlias) return a.isAlias ? -1 : 1;
        return a.value.localeCompare(b.value);
      });
      // Apply the result even when it is empty, so a target with no
      // eligible scopes replaces the previous target's list instead of
      // leaving it on screen.
      this.scopesCache.set(cacheKey, scopes);
      this.availableScopes = scopes;
      this.scopesErrorKey = null;
      this.scopesUnsupportedKey = null;
      return { status: 'ok', scopes };
    } catch {
      if (seq !== this.scopesRequestSeq) return { status: 'superseded' }; // superseded before the catch
      const catalog = this.scopesCache.get('') ?? [...FALLBACK_SCOPES];
      this.availableScopes = filterScopesForBoundary(catalog, target.kind);
      this.scopesUnsupportedKey = null;
      if (cacheKey) this.scopesErrorKey = cacheKey;
      console.warn('Failed to fetch scopes from /api/v1/auth/scopes');
      return { status: 'error' };
    }
  }

  private async loadData(): Promise<void> {
    this.loading = true;
    this.error = null;

    try {
      const [tokensRes, projectsRes] = await Promise.all([
        apiFetch('/api/v1/auth/tokens'),
        apiFetch('/api/v1/projects'),
      ]);

      if (!tokensRes.ok) {
        throw new Error(await extractApiError(tokensRes, 'Failed to load tokens'));
      }
      if (!projectsRes.ok) {
        throw new Error(await extractApiError(projectsRes, 'Failed to load projects'));
      }

      const tokensData = (await tokensRes.json()) as { items?: AccessToken[] };
      const projectsData = (await projectsRes.json()) as { projects?: Project[] };

      this.tokens = tokensData.items || [];
      this.projects = projectsData.projects || [];
      this.dataLoaded = true;
      if (this.prefill && this.prefill !== this.appliedPrefill) {
        void this.applyPrefill(this.prefill);
      }
    } catch (err) {
      console.error('Failed to load token data:', err);
      this.error = err instanceof Error ? err.message : 'Failed to load data';
    } finally {
      this.loading = false;
    }
  }

  private getProjectName(projectId: string): string {
    const project = this.projects.find((p) => p.id === projectId);
    return project?.name || project?.slug || projectId;
  }

  /** The Boundary cell: a Hub badge, the project name, or "Unknown". */
  private renderBoundaryCell(token: AccessToken) {
    const kind = tokenBoundaryKind(token);
    if (kind === 'hub') {
      return html`<sl-tooltip content="Any project you can currently access">
        <span class="boundary-hub">Hub</span>
      </sl-tooltip>`;
    }
    const projectId = token.boundary?.projectId || token.projectId || '';
    if (kind === 'project' && projectId) {
      return html`<span class="project-name">${this.getProjectName(projectId)}</span>`;
    }
    return html`<span class="project-name">Unknown</span>`;
  }

  private getTokenStatus(token: AccessToken): 'revoked' | 'expired' | 'active' {
    if (token.revoked) return 'revoked';
    if (token.expiresAt && new Date(token.expiresAt) < new Date()) return 'expired';
    return 'active';
  }

  // ── Create dialog ──────────────────────────────────────────────────

  private async applyPrefill(prefill: TokenPrefill): Promise<void> {
    this.appliedPrefill = prefill;
    const applySeq = ++this.prefillApplySeq;
    const drops = [...prefill.drops];

    const boundaryKind: TokenBoundaryKind = prefill.boundary;
    let projectId = '';
    if (boundaryKind === 'project') {
      if (prefill.project) {
        const matched = resolvePrefillProject(prefill.project, this.projects);
        if (matched) {
          projectId = matched.id;
        } else {
          drops.push('Project could not be preselected');
        }
      } else if (!prefill.projectSpecified && this.projects.length === 1) {
        projectId = this.projects[0].id;
      }
    }

    this.createName = prefill.name ?? '';
    this.createBoundaryKind = boundaryKind;
    this.createProjectId = projectId;
    this.createScopes = new Set();
    this.createExpiry = prefill.expiry;
    this.createPurpose = prefill.purpose ?? '';
    this.createLabels = prefill.labels.map((l) => ({ key: l.key, value: l.value }));
    this.createError = null;
    this.scopeFilter = '';
    this.collapsedGroups = new Set();
    this.prefilledFromLink = true;
    this.prefillDrops = drops;
    this.createDialogOpen = true;

    const target: ScopesTarget =
      boundaryKind === 'hub' ? { kind: 'hub' } : { kind: 'project', projectId };

    if (boundaryKind === 'project' && !projectId) {
      if (prefill.scopes.length > 0) {
        this.prefillDrops = [
          ...this.prefillDrops,
          'Dropped prefilled scopes because no project is selected to verify eligibility',
        ];
      }
      await this.loadScopes(target);
      return;
    }

    this.prefillScopesLoading = prefill.scopes.length > 0;
    const scopeResult = await this.loadScopes(target);
    this.prefillScopesLoading = false;

    if (applySeq !== this.prefillApplySeq || !this.createDialogOpen || !this.prefilledFromLink) {
      return;
    }
    if (scopeResult.status === 'superseded') {
      return;
    }
    if (scopeResult.status === 'forbidden') {
      const nextDrops = [...this.prefillDrops];
      if (boundaryKind === 'project' && projectId) {
        this.createProjectId = '';
        nextDrops.push('Project could not be preselected');
      }
      if (prefill.scopes.length > 0) {
        nextDrops.push('Dropped prefilled scopes because eligibility could not be verified');
      }
      this.prefillDrops = nextDrops;
      return;
    }
    if (scopeResult.status !== 'ok') {
      if (prefill.scopes.length > 0) {
        this.prefillDrops = [
          ...this.prefillDrops,
          'Dropped prefilled scopes because eligibility could not be verified',
        ];
      }
      return;
    }

    if (prefill.scopes.length === 0) {
      return;
    }

    const loadedScopes = scopeResult.scopes ?? [];
    const hasEligibility = loadedScopes.some((s) => typeof s.eligible === 'boolean');
    if (!hasEligibility) {
      this.prefillDrops = [
        ...this.prefillDrops,
        'Dropped prefilled scopes because eligibility could not be verified',
      ];
      return;
    }

    const optionMap = new Map(loadedScopes.map((s) => [s.value, s]));
    const selected = new Set<string>();
    const droppedScopes: string[] = [];
    for (const scopeId of prefill.scopes) {
      const option = optionMap.get(scopeId);
      if (option && option.eligible === true) {
        selected.add(scopeId);
      } else {
        droppedScopes.push(scopeId);
      }
    }
    this.createScopes = selected;
    if (droppedScopes.length > 0) {
      this.prefillDrops = [
        ...this.prefillDrops,
        `Dropped unavailable or ineligible scopes: ${droppedScopes.join(', ')}`,
      ];
    }
  }

  private openCreateDialog(): void {
    this.prefillApplySeq++;
    this.prefilledFromLink = false;
    this.prefillDrops = [];
    this.prefillScopesLoading = false;
    this.createName = '';
    this.createBoundaryKind = 'project';
    this.createProjectId = this.projects.length === 1 ? this.projects[0].id : '';
    this.createScopes = new Set();
    this.createExpiry = '90';
    this.createPurpose = '';
    this.createLabels = [];
    this.createError = null;
    this.scopeFilter = '';
    this.collapsedGroups = new Set();
    this.createDialogOpen = true;
    void this.loadScopes(this.currentScopesTarget());
  }

  private handleBoundaryChange(kind: TokenBoundaryKind): void {
    if (kind === this.createBoundaryKind) return;
    this.prefillApplySeq++;
    this.prefillScopesLoading = false;
    this.createBoundaryKind = kind;
    // Eligibility differs per boundary; clear the selection rather than
    // silently submitting scopes chosen for the other boundary.
    this.createScopes = new Set();
    void this.loadScopes(this.currentScopesTarget());
  }

  private handleProjectChange(projectId: string): void {
    this.prefillApplySeq++;
    this.prefillScopesLoading = false;
    this.createProjectId = projectId;
    // Selected scopes may no longer be eligible under the new project;
    // clear them rather than silently submitting a stale selection.
    this.createScopes = new Set();
    void this.loadScopes(this.currentScopesTarget());
  }

  private addLabelRow(): void {
    if (this.createLabels.length >= MAX_TOKEN_LABELS) return;
    this.createLabels = [...this.createLabels, { key: '', value: '' }];
  }

  private updateLabelRow(index: number, field: keyof LabelRow, value: string): void {
    this.createLabels = this.createLabels.map((row, i) =>
      i === index ? { ...row, [field]: value } : row
    );
  }

  private removeLabelRow(index: number): void {
    this.createLabels = this.createLabels.filter((_, i) => i !== index);
  }

  private closeCreateDialog(): void {
    this.prefillApplySeq++;
    this.createDialogOpen = false;
    this.prefilledFromLink = false;
    this.prefillDrops = [];
    this.prefillScopesLoading = false;
  }

  private toggleGroup(resource: string): void {
    const next = new Set(this.collapsedGroups);
    if (next.has(resource)) {
      next.delete(resource);
    } else {
      next.add(resource);
    }
    this.collapsedGroups = next;
  }

  private toggleScope(scope: string): void {
    const option = this.availableScopes.find((s) => s.value === scope);
    if (option?.eligible === false) return; // defense in depth; checkbox is also disabled
    const next = new Set(this.createScopes);
    if (next.has(scope)) {
      next.delete(scope);
    } else {
      next.add(scope);
    }
    this.createScopes = next;
  }

  private async handleCreate(e: Event): Promise<void> {
    e.preventDefault();

    const name = this.createName.trim();
    if (!name) {
      this.createError = 'Name is required';
      return;
    }
    const isHub = this.createBoundaryKind === 'hub';
    if (!isHub && !this.createProjectId) {
      this.createError = 'Project is required';
      return;
    }

    if (this.createScopes.size === 0) {
      this.createError = 'At least one scope is required';
      return;
    }

    // Client-side hints only; the server validates purpose and labels.
    const purpose = this.createPurpose.trim();
    if (new TextEncoder().encode(purpose).length > MAX_TOKEN_PURPOSE_BYTES) {
      this.createError = `Purpose must be at most ${MAX_TOKEN_PURPOSE_BYTES} bytes`;
      return;
    }
    const { labels, error: labelsError } = buildTokenLabels(this.createLabels);
    if (labelsError) {
      this.createError = labelsError;
      return;
    }

    const durationMs = getExpiryPresetDurationMs(this.createExpiry);
    if (durationMs === undefined) {
      this.createError = 'Invalid expiration preset';
      return;
    }

    this.createLoading = true;
    this.createError = null;

    try {
      const expiresAt = new Date(Date.now() + durationMs);

      const body: Record<string, unknown> = {
        name,
        boundary: isHub ? { kind: 'hub' } : { kind: 'project', projectId: this.createProjectId },
        scopes: Array.from(this.createScopes),
        expiresAt: expiresAt.toISOString(),
      };
      if (purpose) body.purpose = purpose;
      if (labels) body.labels = labels;

      const response = await apiFetch('/api/v1/auth/tokens', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body),
      });

      if (!response.ok) {
        const info = await parseApiError(response, 'Failed to create token');
        let message = info.message;
        // scope_violation carries {selector, reason} (ptone/scion#2122); name
        // the denied selector so the user knows which checkbox to remove,
        // without duplicating the server's reason vocabulary here.
        if (info.code === 'scope_violation' && typeof info.details?.selector === 'string') {
          message = `${message} (scope: ${info.details.selector})`;
        }
        throw new Error(message);
      }

      const data = (await response.json()) as { token: string };

      this.closeCreateDialog();
      this.revealToken = data.token;
      this.revealCopied = false;
      this.revealDialogOpen = true;

      await this.loadData();
    } catch (err) {
      console.error('Failed to create token:', err);
      this.createError = err instanceof Error ? err.message : 'Failed to create token';
    } finally {
      this.createLoading = false;
    }
  }

  // ── Revoke / Delete ────────────────────────────────────────────────

  private async handleRevoke(token: AccessToken): Promise<void> {
    if (
      !(await showConfirm(
        `Revoke token "${token.name}"? It will no longer be usable for authentication.`
      ))
    ) {
      return;
    }

    this.actionLoadingId = token.id;
    try {
      const response = await apiFetch(`/api/v1/auth/tokens/${token.id}/revoke`, {
        method: 'POST',
      });

      if (!response.ok && response.status !== 204) {
        throw new Error(await extractApiError(response, 'Failed to revoke token'));
      }

      await this.loadData();
    } catch (err) {
      console.error('Failed to revoke token:', err);
      showToast(err instanceof Error ? err.message : 'Failed to revoke');
    } finally {
      this.actionLoadingId = null;
    }
  }

  private async handleDelete(token: AccessToken): Promise<void> {
    if (!(await showConfirm(`Permanently delete token "${token.name}"? This cannot be undone.`))) {
      return;
    }

    this.actionLoadingId = token.id;
    try {
      const response = await apiFetch(`/api/v1/auth/tokens/${token.id}`, {
        method: 'DELETE',
      });

      if (!response.ok && response.status !== 204) {
        throw new Error(await extractApiError(response, 'Failed to delete token'));
      }

      await this.loadData();
    } catch (err) {
      console.error('Failed to delete token:', err);
      showToast(err instanceof Error ? err.message : 'Failed to delete');
    } finally {
      this.actionLoadingId = null;
    }
  }

  // ── Copy ───────────────────────────────────────────────────────────

  private async copyToken(): Promise<void> {
    if (await copyToClipboard(this.revealToken)) {
      this.revealCopied = true;
      setTimeout(() => {
        this.revealCopied = false;
      }, 2000);
      return;
    }
    // Fallback: select the text so it can be copied by hand, and say so.
    const el = this.shadowRoot?.querySelector('.token-value') as HTMLElement | null;
    if (!el) {
      showCopyFailedToast();
      return;
    }
    const range = document.createRange();
    range.selectNodeContents(el);
    const sel = window.getSelection();
    sel?.removeAllRanges();
    sel?.addRange(range);
    showToast('Could not copy. The token is selected: press Ctrl/Cmd+C.', 'danger');
  }

  // ── Formatting ─────────────────────────────────────────────────────

  // ── Rendering ──────────────────────────────────────────────────────

  override render() {
    if (this.loading) {
      return html`
        <div class="loading-state">
          <sl-spinner></sl-spinner>
          <p>Loading access tokens...</p>
        </div>
      `;
    }

    if (this.error) {
      return html`
        <div class="error-state">
          <sl-icon name="exclamation-triangle"></sl-icon>
          <h2>Failed to Load</h2>
          <p>There was a problem loading your access tokens.</p>
          <div class="error-details">${this.error}</div>
          <sl-button variant="primary" @click=${() => this.loadData()}>
            <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
            Retry
          </sl-button>
        </div>
      `;
    }

    return html`
      <div class="list-header">
        <sl-button variant="primary" @click=${this.openCreateDialog}>
          <sl-icon slot="prefix" name="plus-lg"></sl-icon>
          Create Token
        </sl-button>
      </div>
      ${this.tokens.length === 0 ? this.renderEmpty() : this.renderTable()}
      ${this.renderCreateDialog()} ${this.renderRevealDialog()}
    `;
  }

  private renderEmpty() {
    return html`
      <div class="empty-state">
        <sl-icon name="key"></sl-icon>
        <h3>No Access Tokens</h3>
        <p>
          Create user access tokens to authenticate CI/CD pipelines and automation tools with one
          project, or with every project you can currently access.
        </p>
        <sl-button variant="primary" size="small" @click=${this.openCreateDialog}>
          <sl-icon slot="prefix" name="plus-lg"></sl-icon>
          Create Token
        </sl-button>
      </div>
    `;
  }

  private renderTable() {
    return html`
      <div class="table-container">
        <table>
          <thead>
            <tr>
              <th>Name</th>
              <th>Status</th>
              <th class="hide-mobile">Boundary</th>
              <th class="hide-mobile">Scopes</th>
              <th class="hide-mobile">Created</th>
              <th class="hide-mobile">Last Used</th>
              <th>Expires</th>
              <th class="actions-cell"></th>
            </tr>
          </thead>
          <tbody>
            ${this.tokens.map((token) => this.renderRow(token))}
          </tbody>
        </table>
      </div>
    `;
  }

  private renderRow(token: AccessToken) {
    const status = this.getTokenStatus(token);
    const isActionLoading = this.actionLoadingId === token.id;

    return html`
      <tr class=${status === 'revoked' ? 'revoked' : ''}>
        <td class="key-cell">
          <div class="key-info">
            <div
              class="key-icon"
              style="background: var(--sl-color-primary-100, #dbeafe); color: var(--sl-color-primary-600, #2563eb);"
            >
              <sl-icon name="key"></sl-icon>
            </div>
            <div>
              ${token.name}
              <div class="project-name">${token.prefix}</div>
              ${token.purpose ? html`<div class="token-purpose">${token.purpose}</div>` : nothing}
              ${token.labels && Object.keys(token.labels).length > 0
                ? html`<div class="token-labels">
                    ${Object.entries(token.labels)
                      .sort(([a], [b]) => a.localeCompare(b))
                      .map(([key, value]) => html`<span class="label-chip">${key}=${value}</span>`)}
                  </div>`
                : nothing}
            </div>
          </div>
        </td>
        <td>
          ${status === 'revoked'
            ? html`<span class="status-revoked">Revoked</span>`
            : status === 'expired'
              ? html`<span class="status-expired">Expired</span>`
              : html`<span class="status-active">Active</span>`}
        </td>
        <td class="hide-mobile">${this.renderBoundaryCell(token)}</td>
        <td class="hide-mobile">
          <div class="scopes-cell">
            ${token.scopes.map((scope) => html`<span class="scope-badge">${scope}</span>`)}
          </div>
        </td>
        <td class="hide-mobile">
          <span class="meta-text">${formatRelative(token.created)}</span>
        </td>
        <td class="hide-mobile">
          <span class="meta-text">
            ${token.lastUsed ? formatRelative(token.lastUsed) : '\u2014'}
          </span>
        </td>
        <td>
          <span class="meta-text">
            ${token.expiresAt
              ? formatInstantWithZone(token.expiresAt) || token.expiresAt
              : '\u2014'}
          </span>
        </td>
        <td class="actions-cell">
          ${status === 'active'
            ? html`
                <sl-icon-button
                  name="x-circle"
                  label="Revoke"
                  ?disabled=${isActionLoading}
                  @click=${() => this.handleRevoke(token)}
                ></sl-icon-button>
              `
            : nothing}
          <sl-icon-button
            name="trash"
            label="Delete"
            ?disabled=${isActionLoading}
            @click=${() => this.handleDelete(token)}
          ></sl-icon-button>
        </td>
      </tr>
    `;
  }

  /**
   * Filter scopes by the current search term, matching against
   * the scope value, description, or resource type label.
   */
  private getFilteredScopes(): ScopeOption[] {
    const filter = this.scopeFilter.toLowerCase().trim();
    if (!filter) return this.availableScopes;
    return this.availableScopes.filter(
      (scope) =>
        scope.value.toLowerCase().includes(filter) ||
        scope.description.toLowerCase().includes(filter) ||
        (RESOURCE_TYPE_LABELS[scope.resource] || scope.resource).toLowerCase().includes(filter)
    );
  }

  private renderPrefillReviewSummary() {
    const isHub = this.createBoundaryKind === 'hub';
    const selectedProject = this.createProjectId
      ? this.projects.find((p) => p.id === this.createProjectId)
      : undefined;
    const optionMap = new Map(this.availableScopes.map((s) => [s.value, s]));
    const selectedScopeIds = Array.from(this.createScopes).sort((a, b) => a.localeCompare(b));
    const isLongExpiry = this.createExpiry === '180' || this.createExpiry === '365';

    let projectDisplay = 'None selected';
    if (selectedProject) {
      if (selectedProject.name && selectedProject.slug) {
        projectDisplay = `${selectedProject.name} (${selectedProject.slug})`;
      } else {
        projectDisplay = selectedProject.name || selectedProject.slug || selectedProject.id;
      }
    }

    return html`
      <div
        class="prefill-review-summary"
        data-testid="prefill-review-summary"
        role="region"
        tabindex="-1"
        aria-label="Pre-filled token summary"
      >
        <div class="prefill-review-title">Effective Token Access Summary</div>

        <div class="prefill-review-row">
          <div class="prefill-review-label">Target Boundary</div>
          <div class="prefill-review-value" data-testid="prefill-summary-boundary">
            ${isHub
              ? html`<span class="prefill-summary-hub-badge">
                  <sl-icon name="exclamation-triangle"></sl-icon>
                  Hub — all accessible projects
                </span>`
              : html`<span>Project: ${projectDisplay}</span>`}
          </div>
        </div>

        <div class="prefill-review-row">
          <div class="prefill-review-label">Selected Scopes (${selectedScopeIds.length})</div>
          <div class="prefill-summary-scopes" data-testid="prefill-summary-scopes">
            ${this.prefillScopesLoading
              ? html`<span class="meta-text">Checking scope eligibility...</span>`
              : selectedScopeIds.length === 0
                ? html`<span class="meta-text">No scopes selected</span>`
                : selectedScopeIds.map((scopeId) => {
                    const opt = optionMap.get(scopeId);
                    const expandsTo = opt?.isAlias ? opt.expandsTo : undefined;
                    return html`
                      <div class="prefill-summary-scope-item" data-testid="prefill-summary-scope">
                        <span class="scope-badge">${scopeId}</span>
                        ${expandsTo && expandsTo.length > 0
                          ? html`<span class="prefill-alias-expansion">
                              expands to: ${expandsTo.join(', ')}
                            </span>`
                          : nothing}
                      </div>
                    `;
                  })}
          </div>
        </div>

        <div class="prefill-review-row">
          <div class="prefill-review-label">Expiry</div>
          <div class="prefill-review-value" data-testid="prefill-summary-expiry">
            <span>${formatExpiryPresetLabel(this.createExpiry)}</span>
            ${isLongExpiry
              ? html`<span class="prefill-summary-expiry-callout">Long lifetime</span>`
              : nothing}
          </div>
        </div>
      </div>
    `;
  }

  private renderCreateDialog() {
    const filteredScopes = this.getFilteredScopes();
    const groups = groupScopesByResource(filteredScopes);
    const isHub = this.createBoundaryKind === 'hub';
    const scopesKey = scopesCacheKey(this.currentScopesTarget());

    return html`
      <sl-dialog
        label="Create Access Token"
        ?open=${this.createDialogOpen}
        @sl-request-close=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          this.closeCreateDialog();
        }}
        @sl-initial-focus=${(e: Event) => {
          if (e.target !== e.currentTarget) return;
          if (!this.prefilledFromLink) return;
          e.preventDefault();
          const summary = this.shadowRoot?.querySelector<HTMLElement>(
            '[data-testid="prefill-review-summary"]'
          );
          summary?.focus();
        }}
      >
        <form class="dialog-form" @submit=${this.handleCreate}>
          ${this.prefilledFromLink
            ? html`
                <sl-alert variant="warning" open data-testid="prefill-untrusted-notice">
                  <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
                  Pre-filled from a link. Treat link values as untrusted — review every permission
                  below and edit any field before creating.
                </sl-alert>
              `
            : nothing}
          ${this.viewAsMember
            ? html`
                <sl-alert
                  variant="primary"
                  open
                  class="view-as-member-token-note"
                  data-testid="view-as-member-token-note"
                >
                  <sl-icon slot="icon" name="info-circle"></sl-icon>
                  Viewing as member: tokens created in this mode are frozen at member permissions
                  for their lifetime.
                </sl-alert>
              `
            : nothing}
          ${this.prefilledFromLink ? this.renderPrefillReviewSummary() : nothing}
          ${this.prefilledFromLink && this.prefillDrops.length > 0
            ? html`
                <sl-alert variant="neutral" open data-testid="prefill-drops-notice">
                  <sl-icon slot="icon" name="info-circle"></sl-icon>
                  <div>
                    <strong>Some link parameters were dropped or adjusted:</strong>
                    <ul class="prefill-drops-list">
                      ${this.prefillDrops.map((drop) => html`<li>${drop}</li>`)}
                    </ul>
                  </div>
                </sl-alert>
              `
            : nothing}
          <sl-input
            label="Name"
            placeholder="e.g. github-actions, ci-deploy"
            value=${this.createName}
            @sl-input=${(e: Event) => {
              this.createName = (e.target as HTMLInputElement).value;
            }}
            required
          ></sl-input>

          <sl-radio-group
            class="boundary-choice"
            label="Boundary"
            .value=${this.createBoundaryKind}
            @sl-change=${(e: Event) => {
              this.handleBoundaryChange((e.target as HTMLInputElement).value as TokenBoundaryKind);
            }}
          >
            <sl-radio value="project">Project</sl-radio>
            <sl-radio value="hub">Hub: any project you can currently access</sl-radio>
          </sl-radio-group>

          ${isHub
            ? nothing
            : html`<sl-select
                label="Project"
                placeholder="Select a project"
                value=${this.createProjectId}
                @sl-change=${(e: Event) => {
                  this.handleProjectChange((e.target as HTMLSelectElement).value);
                }}
                required
              >
                ${this.projects.map(
                  (project) =>
                    html`<sl-option value=${project.id}
                      >${project.name || project.slug || project.id}</sl-option
                    >`
                )}
              </sl-select>`}

          <div class="dialog-hint reach-note">
            Scopes set the most a token can do. Each request is allowed only if the token has the
            scope and your account currently has that access. If your access changes, the token's
            reach changes with it.
          </div>

          <div>
            <div class="field-label">
              Scopes
              ${this.createScopes.size > 0
                ? html`<span class="scope-selected-count"
                    >(${this.createScopes.size} selected)</span
                  >`
                : nothing}
            </div>
            ${this.scopesErrorKey && this.scopesErrorKey === scopesKey
              ? html`<div class="dialog-error">
                  Could not check which scopes you can select for this
                  ${isHub ? 'hub token' : 'project'}. Showing the catalog with no eligibility -- the
                  server still enforces access when you submit.
                </div>`
              : nothing}
            ${this.scopesUnsupportedKey && this.scopesUnsupportedKey === scopesKey
              ? html`<div class="dialog-hint scopes-unsupported">
                  Eligibility is not available on this hub; the server checks scopes when you create
                  the token.
                </div>`
              : nothing}
            <div class="scope-selector">
              <div class="scope-search">
                <sl-input
                  aria-label="Filter scopes"
                  placeholder="Filter scopes..."
                  size="small"
                  clearable
                  value=${this.scopeFilter}
                  @sl-input=${(e: Event) => {
                    this.scopeFilter = (e.target as HTMLInputElement).value;
                  }}
                >
                  <sl-icon name="search" slot="prefix"></sl-icon>
                </sl-input>
              </div>
              ${groups.length === 0
                ? html`<div class="scope-no-results">No scopes match "${this.scopeFilter}"</div>`
                : groups.map(([resource, scopes]) => this.renderScopeGroup(resource, scopes))}
            </div>
          </div>

          <sl-select
            label="Expires in"
            value=${this.createExpiry}
            @sl-change=${(e: Event) => {
              this.createExpiry = (e.target as HTMLSelectElement).value;
            }}
          >
            ${TOKEN_EXPIRY_PRESETS.map(
              (preset) => html`<sl-option value=${preset.value}>${preset.selectLabel}</sl-option>`
            )}
          </sl-select>

          <sl-input
            label="Purpose (optional)"
            help-text="Descriptive only. Cannot be changed after creation."
            placeholder="e.g. nightly deploy from CI"
            value=${this.createPurpose}
            @sl-input=${(e: Event) => {
              this.createPurpose = (e.target as HTMLInputElement).value;
            }}
          ></sl-input>

          <div class="labels-editor">
            <div class="field-label">Labels (optional)</div>
            ${this.createLabels.map(
              (row, i) => html`
                <div class="label-row">
                  <sl-input
                    size="small"
                    aria-label="Label key"
                    placeholder="key"
                    value=${row.key}
                    @sl-input=${(e: Event) => {
                      this.updateLabelRow(i, 'key', (e.target as HTMLInputElement).value);
                    }}
                  ></sl-input>
                  <sl-input
                    size="small"
                    aria-label="Label value"
                    placeholder="value"
                    value=${row.value}
                    @sl-input=${(e: Event) => {
                      this.updateLabelRow(i, 'value', (e.target as HTMLInputElement).value);
                    }}
                  ></sl-input>
                  <sl-icon-button
                    name="x-lg"
                    label="Remove label"
                    @click=${() => this.removeLabelRow(i)}
                  ></sl-icon-button>
                </div>
              `
            )}
            <sl-button
              size="small"
              variant="text"
              ?disabled=${this.createLabels.length >= MAX_TOKEN_LABELS}
              @click=${this.addLabelRow}
            >
              <sl-icon slot="prefix" name="plus-lg"></sl-icon>
              Add label
            </sl-button>
            <div class="scope-selected-count">
              Up to ${MAX_TOKEN_LABELS} key=value labels. Labels describe the token; they do not
              identify an agent. Cannot be changed after creation.
            </div>
          </div>

          ${this.createError ? html`<div class="dialog-error">${this.createError}</div>` : nothing}
        </form>

        <sl-button
          slot="footer"
          variant="default"
          @click=${this.closeCreateDialog}
          ?disabled=${this.createLoading}
        >
          Cancel
        </sl-button>
        <sl-button
          slot="footer"
          variant="primary"
          ?loading=${this.createLoading}
          ?disabled=${this.createLoading}
          @click=${this.handleCreate}
        >
          Create Token
        </sl-button>
      </sl-dialog>
    `;
  }

  private renderScopeGroup(resource: string, scopes: ScopeOption[]) {
    const isCollapsed = this.collapsedGroups.has(resource);
    const label = RESOURCE_TYPE_LABELS[resource] || resource;
    const selectedInGroup = scopes.filter((s) => this.createScopes.has(s.value)).length;
    const aliases = scopes.filter((s) => s.isAlias);
    const regularScopes = scopes.filter((s) => !s.isAlias);

    return html`
      <div class="scope-group">
        <div
          class="scope-group-header"
          @click=${() => this.toggleGroup(resource)}
          role="button"
          tabindex="0"
          aria-expanded=${!isCollapsed}
          @keydown=${(e: KeyboardEvent) => {
            if (e.key === 'Enter' || e.key === ' ') {
              e.preventDefault();
              this.toggleGroup(resource);
            }
          }}
        >
          <sl-icon name="chevron-down" class=${isCollapsed ? 'collapsed' : ''}></sl-icon>
          ${label}
          <span class="scope-group-count"
            >${selectedInGroup > 0 ? `${selectedInGroup}/` : ''}${scopes.length}</span
          >
        </div>
        ${isCollapsed
          ? nothing
          : html`
              <div class="scope-group-items">
                ${aliases.map((scope) => this.renderAliasScope(scope))}
                <div class="scope-checkboxes">
                  ${regularScopes.map((scope) => this.renderScopeCheckbox(scope))}
                </div>
              </div>
            `}
      </div>
    `;
  }

  private renderAliasScope(scope: ScopeOption) {
    const ineligible = scope.eligible === false;
    return html`
      <div class="scope-alias-item">
        <sl-checkbox
          ?checked=${this.createScopes.has(scope.value)}
          ?disabled=${ineligible}
          @sl-change=${() => this.toggleScope(scope.value)}
        >
          <span class="scope-checkbox-label">${scope.label}</span>
          <br />
          <span class="scope-checkbox-desc">${scope.description}</span>
          <br />
          <span class="scope-alias-badge">
            <sl-icon name="collection"></sl-icon>
            Alias${scope.expandsTo ? ` — expands to ${scope.expandsTo.length} scopes` : ''}
          </span>
          ${ineligible
            ? html`<br /><span class="scope-ineligible-reason"
                  >Not
                  selectable${scope.ineligibleMembers?.length
                    ? `: missing ${scope.ineligibleMembers.join(', ')}`
                    : ''}</span
                >`
            : nothing}
        </sl-checkbox>
      </div>
    `;
  }

  private renderScopeCheckbox(scope: ScopeOption) {
    const ineligible = scope.eligible === false;
    return html`
      <div class="scope-checkbox-item">
        <sl-checkbox
          ?checked=${this.createScopes.has(scope.value)}
          ?disabled=${ineligible}
          @sl-change=${() => this.toggleScope(scope.value)}
        >
          <span class="scope-checkbox-label">${scope.label}</span>
          ${scope.eligibilityKind === 'relationship'
            ? html`<span class="scope-relationship-badge"
                >${relationshipBadgeText(scope.value)}</span
              >`
            : nothing}
          <br />
          <span class="scope-checkbox-desc">${scope.description}</span>
          ${ineligible
            ? html`<br /><span class="scope-ineligible-reason"
                  >Not selectable:
                  ${formatEligibilityReason(scope.eligibilityReason, this.createBoundaryKind)}</span
                >`
            : nothing}
        </sl-checkbox>
      </div>
    `;
  }

  private renderRevealDialog() {
    return html`
      <sl-dialog
        label="Token Created"
        ?open=${this.revealDialogOpen}
        @sl-request-close=${() => {
          this.revealDialogOpen = false;
        }}
        @sl-after-hide=${(e: Event) => {
          // Keep the token value only while the dialog is shown.
          if (e.target === e.currentTarget) this.revealToken = '';
        }}
      >
        <div class="token-reveal">
          <div class="dialog-hint">
            <sl-icon name="exclamation-triangle"></sl-icon>
            Copy this token now. You won't be able to see it again.
          </div>

          <div class="token-value">${this.revealToken}</div>

          <div class="token-copy-row">
            <sl-button variant="primary" size="small" @click=${this.copyToken}>
              <sl-icon slot="prefix" name=${this.revealCopied ? 'check-lg' : 'clipboard'}></sl-icon>
              ${this.revealCopied ? 'Copied!' : 'Copy to clipboard'}
            </sl-button>
          </div>
        </div>

        <sl-button
          slot="footer"
          variant="primary"
          @click=${() => {
            this.revealDialogOpen = false;
          }}
        >
          Done
        </sl-button>
      </sl-dialog>
    `;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-token-list': ScionTokenList;
  }
}
