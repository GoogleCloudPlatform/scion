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
 * Typed client models, visibility predicates, preflight/error formatting, and
 * API helpers for in-place shared-to-clone-per-agent workspace migration
 * (ptone/scion#10857).
 */

import { apiFetch, extractApiError } from './api.js';
import { can, isEmptyPerAgentWorkspace, isSharedWorkspace, type Project } from '../shared/types.js';

export type WorkspaceMigrationTargetMode = 'clone-per-agent';
export type WorkspaceMigrationReincarnateScope = 'none' | 'running' | 'all';
export type WorkspaceMigrationCheckStatus = 'ok' | 'warn' | 'block';
export type WorkspaceMigrationResolveAction = 'retry' | 'abandon';

export type WorkspaceMigrationState =
  | 'dry_run'
  | 'claimed'
  | 'moving'
  | 'committing'
  | 'reincarnating'
  | 'rolling_back'
  | 'completed'
  | 'completed_with_warnings'
  | 'failed'
  | 'needs_attention';

export type WorkspaceMigrationReincarnationOutcome = 'pending' | 'completed' | 'failed' | 'skipped';

export interface WorkspaceMigrationPreflightCheck {
  check: string;
  status: WorkspaceMigrationCheckStatus;
  detail?: string;
  agents?: string[];
}

export interface WorkspaceMigrationReincarnation {
  agentId: string;
  reincarnationId?: string;
  outcome: WorkspaceMigrationReincarnationOutcome;
  detail?: string;
}

export interface ProjectWorkspaceMigration {
  id: string;
  projectId: string;
  fromMode: string;
  toMode: string;
  gitRemote: string;
  defaultBranch: string;
  preserveAs: string;
  state: WorkspaceMigrationState;
  step?: string;
  errorCode?: string;
  errorDetail?: string;
  leaseOwner?: string;
  leaseExpiresAt?: string;
  reincarnateScope?: WorkspaceMigrationReincarnateScope;
  reincarnations?: WorkspaceMigrationReincarnation[];
  initiatorId?: string;
  createdAt: string;
  updatedAt: string;
  completedAt?: string;
  staleAgentCount?: number;
  staleAgentIds?: string[];
}

export interface StartWorkspaceMigrationRequest {
  targetMode: WorkspaceMigrationTargetMode;
  gitRemote?: string;
  defaultBranch?: string;
  preserveAs?: string;
  reincarnate?: WorkspaceMigrationReincarnateScope;
  dryRun?: boolean;
}

export interface DryRunWorkspaceMigrationResponse {
  migration?: ProjectWorkspaceMigration;
  preflight: WorkspaceMigrationPreflightCheck[];
}

export interface WorkspaceMigrationBlockedResponse {
  code: string;
  preflight: WorkspaceMigrationPreflightCheck[];
}

export interface StartWorkspaceMigrationResult {
  status: number;
  migration: ProjectWorkspaceMigration;
}

export class WorkspaceMigrationBlockedError extends Error {
  readonly code: string;
  readonly preflight: WorkspaceMigrationPreflightCheck[];

  constructor(code: string, preflight: WorkspaceMigrationPreflightCheck[]) {
    super(describeWorkspaceMigrationError(code));
    this.name = 'WorkspaceMigrationBlockedError';
    this.code = code;
    this.preflight = preflight;
  }
}

export const DEFAULT_PRESERVE_AS = 'orig-workspace';
export const DEFAULT_BRANCH = 'main';
export const PRESERVE_AS_SLUG_PATTERN = /^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$/;

export function isValidPreserveAsSlug(value: string): boolean {
  const trimmed = value.trim();
  return trimmed.length > 0 && trimmed.length <= 63 && PRESERVE_AS_SLUG_PATTERN.test(trimmed);
}

/**
 * Returns true when `project` is a hub-managed shared-plain project (either a
 * non-git shared project or a git shared-workspace project). Linked projects
 * are excluded (design §1, §5).
 */
export function isProjectSharedPlainHubManaged(project: Project | null | undefined): boolean {
  if (!project) return false;
  if (
    project.projectType === 'linked' ||
    project.labels?.['scion.dev/project-origin'] === 'linked'
  ) {
    return false;
  }
  return isSharedWorkspace(project) || (!project.gitRemote && !isEmptyPerAgentWorkspace(project));
}

/**
 * Menu visibility predicate from design §5:
 * - experiment flag is enabled
 * - project is shared-plain and hub-managed
 * - caller holds `project.update` (does NOT require hub `project.create`)
 */
export function canMigrateProjectWorkspace(
  project: Project | null | undefined,
  flagEnabled: boolean
): boolean {
  if (!flagEnabled || !project) return false;
  return isProjectSharedPlainHubManaged(project) && can(project._capabilities, 'update');
}

export function isWorkspaceMigrationActiveState(state: string | undefined): boolean {
  return (
    state === 'claimed' ||
    state === 'moving' ||
    state === 'committing' ||
    state === 'reincarnating' ||
    state === 'rolling_back'
  );
}

export function isWorkspaceMigrationTerminalState(state: string | undefined): boolean {
  return (
    state === 'completed' ||
    state === 'completed_with_warnings' ||
    state === 'failed' ||
    state === 'needs_attention'
  );
}

export interface CheckPresentation {
  title: string;
  fixKind?: 'credentials' | 'rename' | 'retry';
}

interface KnownCheckSpec {
  title: string;
  okTitle: string;
  fixKind?: 'credentials' | 'rename' | 'retry';
}

const KNOWN_CHECK_SPECS: Record<string, KnownCheckSpec> = {
  not_shared_workspace: {
    title: 'Project is not using a shared workspace',
    okTitle: 'Project uses a shared workspace',
  },
  linked_project: {
    title: 'Linked projects cannot be migrated in place',
    okTitle: 'Project is hub-managed',
  },
  agents_transitioning: {
    title: 'Agents are currently starting, stopping, or reincarnating',
    okTitle: 'No agents are currently transitioning',
    fixKind: 'retry',
  },
  running_unsupported_runtime: {
    title: 'Running agents use a runtime that must be stopped before migrating',
    okTitle: 'Running agent runtimes are supported',
  },
  remote_invalid: {
    title: 'Git remote URL is invalid',
    okTitle: 'Git remote URL is valid',
  },
  remote_unreachable: {
    title: 'Git remote could not be reached',
    okTitle: 'Git remote is reachable',
    fixKind: 'credentials',
  },
  branch_missing: {
    title: 'Default branch was not found on the remote',
    okTitle: 'Default branch exists on the remote',
  },
  preserve_dir_conflict: {
    title: 'Shared directory name is already in use',
    okTitle: 'Shared directory name is available',
    fixKind: 'rename',
  },
  cross_filesystem: {
    title: 'Workspace and shared directories are on different filesystems',
    okTitle: 'Workspace and shared directories share a filesystem',
  },
  source_missing: {
    title: 'Project workspace directory was not found on disk',
    okTitle: 'Project workspace directory found on disk',
  },
  storage_migration_running: {
    title: 'A storage migration is currently in progress',
    okTitle: 'No storage migration is in progress',
    fixKind: 'retry',
  },
  migration_active: {
    title: 'Another workspace migration is already in progress',
    okTitle: 'No other workspace migration is active',
  },
  uncommitted_changes: {
    title: 'Uncommitted changes in the shared workspace',
    okTitle: 'No uncommitted changes in the shared workspace',
  },
  unpushed_commits: {
    title: 'Unpushed commits in the shared workspace',
    okTitle: 'No unpushed commits in the shared workspace',
  },
  workspace_git_inspect_skipped: {
    title: 'Workspace git status could not be verified',
    okTitle: 'Workspace git status verified',
  },
  credentials_unverified: {
    title: 'Remote credentials could not be verified by the hub',
    okTitle: 'Remote credentials verified',
    fixKind: 'credentials',
  },
  running_agents: {
    title: 'Running agents will stay on the old workspace until restarted or reincarnated',
    okTitle: 'No running agents on the old workspace',
  },
  local_backend_single_broker: {
    title: 'Preserved workspace is stored only on the local hub host',
    okTitle: 'Shared storage backend available to brokers',
  },
  permissions_irregular: {
    title: 'Some files have permissions that agents may not be able to modify',
    okTitle: 'Workspace file permissions are compatible',
  },
};

/**
 * Formats any check code (known or unknown) into a status-appropriate label
 * and optional fix action. Passing (`ok`) checks receive neutral positive copy
 * and never include remediation actions.
 */
export function presentPreflightCheck(
  code: string,
  status: WorkspaceMigrationCheckStatus = 'block'
): CheckPresentation {
  const known = KNOWN_CHECK_SPECS[code];
  if (known) {
    if (status === 'ok') {
      return { title: known.okTitle };
    }
    return {
      title: known.title,
      ...(known.fixKind ? { fixKind: known.fixKind } : {}),
    };
  }
  const humanized = code
    .replace(/[_-]+/g, ' ')
    .trim()
    .replace(/^\w/, (c) => c.toUpperCase());
  if (status === 'ok') {
    return { title: humanized ? `${humanized} (passed)` : 'Preflight check passed' };
  }
  return { title: humanized || 'Preflight check' };
}

const KNOWN_ERROR_MESSAGES: Record<string, string> = {
  agents_transitioning: 'One or more agents started transitioning while the migration was claimed.',
  running_unsupported_runtime:
    'A running agent is on a runtime that cannot keep its mount across rename.',
  not_shared_workspace: 'This project is no longer using a shared workspace.',
  linked_project: 'Linked projects cannot be migrated in place.',
  remote_invalid: 'The project git remote changed or became invalid before the move.',
  preserve_dir_conflict: 'The target shared directory name already exists.',
  cross_filesystem: 'The workspace and shared directories are on different filesystems.',
  source_missing: 'The source workspace directory could not be found.',
  move_failed: 'Moving the workspace directory failed.',
  commit_failed: 'Updating the project configuration failed.',
  rollback_failed:
    'Automatic rollback failed after a partial move. Administrator intervention is required.',
  resume_ambiguous_state:
    'Disk state is ambiguous after an interrupted migration. Administrator intervention is required.',
  resume_resolve_paths_failed:
    'Resolving workspace paths failed during recovery. Administrator intervention is required.',
  resume_inspect_failed:
    'Inspecting workspace disk state failed during recovery. Administrator intervention is required.',
  lease_expired: 'The migration worker lease expired before the workspace move started.',
  project_changed: 'The project changed before the workspace move started; retry the migration.',
  project_recheck_failed: 'Re-reading the project before the move failed.',
  project_not_found: 'The project no longer exists.',
  project_reader_missing: 'Hub project reader is not configured for migration recovery.',
  paths_resolver_missing: 'Hub path resolver is not configured for migration recovery.',
  agent_recheck_failed: 'Re-reading project agents before the move failed.',
  state_update_failed: 'Updating the migration record state failed.',
  reincarnate_requires_user:
    'Migration committed during background recovery without a user context. Trigger batch reincarnation manually to switch agents.',
  reincarnation_failed: 'One or more agents failed to reincarnate onto the new workspace.',
  reincarnation_list_failed: 'Listing agents for post-migration reincarnation failed.',
  reincarnation_panic: 'An unexpected error occurred during post-migration agent reincarnation.',
  migration_active: 'Another workspace migration is already active for this project.',
  storage_migration_running: 'A hub storage migration is currently running.',
};

export function describeWorkspaceMigrationError(errorCode: string | undefined): string {
  if (!errorCode) return 'Workspace migration failed.';
  const known = KNOWN_ERROR_MESSAGES[errorCode];
  if (known) return known;
  const humanized = errorCode
    .replace(/[_-]+/g, ' ')
    .trim()
    .replace(/^\w/, (c) => c.toUpperCase());
  return humanized ? `Migration error: ${humanized}.` : 'Workspace migration failed.';
}

export async function dryRunWorkspaceMigration(
  projectId: string,
  req: Omit<StartWorkspaceMigrationRequest, 'dryRun'>,
  signal?: AbortSignal
): Promise<DryRunWorkspaceMigrationResponse> {
  const res = await apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/workspace-migrations`,
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ ...req, dryRun: true }),
      ...(signal ? { signal } : {}),
    }
  );
  if (!res.ok) {
    throw new Error(await extractApiError(res, `Preflight check failed (${res.status})`));
  }
  const data = (await res.json()) as Partial<DryRunWorkspaceMigrationResponse>;
  return {
    ...(data.migration ? { migration: data.migration } : {}),
    preflight: Array.isArray(data.preflight) ? data.preflight : [],
  };
}

export async function startWorkspaceMigration(
  projectId: string,
  req: Omit<StartWorkspaceMigrationRequest, 'dryRun'>
): Promise<StartWorkspaceMigrationResult> {
  const res = await apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/workspace-migrations`,
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ ...req, dryRun: false }),
    }
  );
  if (res.status === 409) {
    let parsed: Partial<WorkspaceMigrationBlockedResponse> | null;
    try {
      parsed = (await res.json()) as Partial<WorkspaceMigrationBlockedResponse>;
    } catch {
      parsed = null;
    }
    if (parsed && Array.isArray(parsed.preflight)) {
      throw new WorkspaceMigrationBlockedError(
        parsed.code || 'preflight_blocked',
        parsed.preflight
      );
    }
    throw new Error(
      parsed?.code ? describeWorkspaceMigrationError(parsed.code) : 'Migration blocked (409)'
    );
  }
  if (!res.ok) {
    throw new Error(await extractApiError(res, `Failed to start migration (${res.status})`));
  }
  const data = (await res.json()) as { migration: ProjectWorkspaceMigration };
  return { status: res.status, migration: data.migration };
}

export async function getLatestWorkspaceMigration(
  projectId: string,
  signal?: AbortSignal
): Promise<ProjectWorkspaceMigration | null> {
  const res = await apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/workspace-migrations/latest`,
    signal ? { signal } : undefined
  );
  if (res.status === 404) {
    return null;
  }
  if (!res.ok) {
    throw new Error(await extractApiError(res, `Failed to load migration status (${res.status})`));
  }
  const data = (await res.json()) as { migration?: ProjectWorkspaceMigration };
  return data.migration ?? null;
}

export async function resolveWorkspaceMigration(
  projectId: string,
  migrationId: string,
  action: WorkspaceMigrationResolveAction
): Promise<ProjectWorkspaceMigration> {
  const res = await apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/workspace-migrations/${encodeURIComponent(migrationId)}/resolve`,
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ action }),
    }
  );
  if (!res.ok) {
    throw new Error(await extractApiError(res, `Failed to resolve migration (${res.status})`));
  }
  const data = (await res.json()) as { migration: ProjectWorkspaceMigration };
  return data.migration;
}

export async function reincarnateWorkspaceMigration(
  projectId: string,
  migrationId: string,
  scope: Exclude<WorkspaceMigrationReincarnateScope, 'none'>
): Promise<ProjectWorkspaceMigration> {
  const res = await apiFetch(
    `/api/v1/projects/${encodeURIComponent(projectId)}/workspace-migrations/${encodeURIComponent(migrationId)}/reincarnate`,
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ scope }),
    }
  );
  if (!res.ok) {
    throw new Error(await extractApiError(res, `Failed to reincarnate agents (${res.status})`));
  }
  const data = (await res.json()) as { migration: ProjectWorkspaceMigration };
  return data.migration;
}
