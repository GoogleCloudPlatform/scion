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
 * Hub API client and shared types for Scion Applications
 * (ptone/scion#11027, P8.4 Track B).
 */

import { apiFetch, extractApiError } from './api.js';
import type { ChecklistItem, PlanConflict, PlanViolation } from './project-bundle.js';

export type AppSourceKind = 'scm' | 'upload' | 'local';
export type AppApplyState = 'ok' | 'applying' | 'failed';

export interface AppBindingHistoryEntry {
  digest: string;
  commit?: string;
  ref?: string;
  version?: string;
  at: string;
  by?: string;
}

export interface ProjectAppBinding {
  id: string;
  projectId: string;
  sourceKind: string;
  sourceUrl?: string;
  ref?: string;
  commit?: string;
  digest: string;
  name: string;
  version?: string;
  mountName: string;
  pathOnPath: boolean;
  defaultsDigest?: string;
  applyState: string;
  history?: AppBindingHistoryEntry[];
  revision: number;
  createdAt: string;
  updatedAt: string;
  updatedBy?: string;
}

export interface AppSnapshot {
  digest: string;
  name: string;
  version?: string;
  mountName: string;
  totalBytes: number;
  fileCount: number;
  hasBinaries: boolean;
  sourceUrl?: string;
  sourceCommit?: string;
  createdAt: string;
}

export interface AppLatestDrift {
  commit: string;
  checkedAt?: string;
}

export interface ProjectAppResponse {
  binding: ProjectAppBinding | null;
  snapshot?: AppSnapshot | null;
  latest?: AppLatestDrift | null;
}

export interface SnapshotRef {
  digest: string;
  commit?: string;
  version?: string;
}

export interface ItemChange {
  kind: string;
  slug: string;
  appSlug?: string;
  op: string;
  resolution?: string;
}

export interface ExecChange {
  kind: string;
  target: string;
  op: string;
  summary: string;
  hasBinary?: boolean;
}

export interface SettingMerge {
  key: string;
  oldDefault?: string;
  newDefault?: string;
  current?: string;
  outcome: string;
  effective?: string;
  resolution?: string;
}

export interface UpgradePlan {
  from: SnapshotRef;
  to: SnapshotRef;
  items: ItemChange[];
  executableChanges?: ExecChange[];
  settings?: SettingMerge[];
  envValues?: SettingMerge[];
  newRequirements?: ChecklistItem[];
  conflicts?: PlanConflict[];
  violations?: PlanViolation[];
  warnings?: string[];
  shadowed?: string[];
  affectedAgents?: string[];
}

export interface ProjectAppAttachRequest {
  sourceUrl: string;
  sourceKind?: 'scm' | 'local';
  ref?: string;
  subPath?: string;
  dryRun?: boolean;
  expectedDigest?: string;
  expectedSourceCommit?: string;
  acknowledgeExecutableContent?: boolean;
  resolutions?: Record<string, string>;
}

export interface ProjectAppUpgradeRequest {
  ref?: string;
  dryRun?: boolean;
  expectedRevision: number;
  expectedDigest?: string;
  acknowledgeExecutableContent?: boolean;
  resolutions?: Record<string, string>;
}

export interface ProjectAppRollbackRequest {
  toDigest?: string;
  dryRun?: boolean;
  expectedRevision: number;
  acknowledgeExecutableContent?: boolean;
}

export interface ProjectAppUpgradeResponse {
  dryRun?: boolean;
  unchanged?: boolean;
  snapshotDigest: string;
  sourceCommit?: string;
  plan: UpgradePlan;
  binding?: ProjectAppBinding;
}

export interface ProjectAppDetachResponse {
  detached: boolean;
  projectId: string;
}

/** Formats a git commit SHA as the leading 7 hex characters. */
export function shortCommit(commit: string | undefined): string {
  if (!commit) return '';
  return commit.trim().slice(0, 7);
}

/**
 * Composes an SCM sourceUrl from a repository URL plus optional ref and
 * sub-path so POST /api/v1/projects/import receives a single `sourceUrl`
 * string matching Hub's ExtractSourceRef / scmfetch conventions.
 */
export function buildApplicationSourceUrl(repoUrl: string, ref?: string, subPath?: string): string {
  const base = repoUrl.trim();
  const cleanRef = (ref ?? '').trim();
  const cleanSub = (subPath ?? '').trim().replace(/^\/+|\/+$/g, '');
  if (!base || (!cleanRef && !cleanSub)) {
    return base;
  }

  try {
    const u = new URL(base);
    const hasTreeSegment = u.pathname.includes('/tree/') || u.pathname.includes('/blob/');
    if (hasTreeSegment) {
      return base;
    }
    const cleanPath = u.pathname.replace(/\/+$/, '').replace(/\.git$/, '');
    const targetRef = cleanRef || 'main';
    const encodedRef = targetRef
      .split('/')
      .filter(Boolean)
      .map((seg) => encodeURIComponent(seg))
      .join('/');
    if (cleanSub) {
      const encodedSub = cleanSub
        .split('/')
        .filter(Boolean)
        .map((seg) => encodeURIComponent(seg))
        .join('/');
      u.pathname = `${cleanPath}/tree/${encodedRef}/${encodedSub}`;
      return u.toString();
    }
    u.pathname = `${cleanPath}/tree/${encodedRef}`;
    return u.toString();
  } catch {
    // Non-URL input (e.g. shorthand); return trimmed base as-is for Hub validation.
  }
  return base;
}

/** Fetches the project's application binding, snapshot, and optional drift info. */
export async function fetchProjectApp(projectId: string): Promise<ProjectAppResponse | null> {
  const res = await apiFetch(`/api/v1/projects/${encodeURIComponent(projectId)}/app`);
  if (res.status === 404) {
    return null;
  }
  if (!res.ok) {
    throw new Error(
      await extractApiError(res, `Failed to load application binding (${res.status})`)
    );
  }
  return (await res.json()) as ProjectAppResponse;
}

/** Runs a dry-run or real attach via POST /api/v1/projects/{id}/app/attach. */
export async function attachProjectApp(
  projectId: string,
  req: ProjectAppAttachRequest
): Promise<ProjectAppUpgradeResponse> {
  const res = await apiFetch(`/api/v1/projects/${encodeURIComponent(projectId)}/app/attach`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  });
  if (!res.ok) {
    throw new Error(await extractApiError(res, `Failed to attach application (${res.status})`));
  }
  return (await res.json()) as ProjectAppUpgradeResponse;
}

/** Runs a dry-run or real upgrade via POST /api/v1/projects/{id}/app/upgrade. */
export async function upgradeProjectApp(
  projectId: string,
  req: ProjectAppUpgradeRequest
): Promise<ProjectAppUpgradeResponse> {
  const res = await apiFetch(`/api/v1/projects/${encodeURIComponent(projectId)}/app/upgrade`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  });
  if (!res.ok) {
    throw new Error(await extractApiError(res, `Failed to upgrade application (${res.status})`));
  }
  return (await res.json()) as ProjectAppUpgradeResponse;
}

/** Runs a dry-run or real rollback via POST /api/v1/projects/{id}/app/rollback. */
export async function rollbackProjectApp(
  projectId: string,
  req: ProjectAppRollbackRequest
): Promise<ProjectAppUpgradeResponse> {
  const res = await apiFetch(`/api/v1/projects/${encodeURIComponent(projectId)}/app/rollback`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  });
  if (!res.ok) {
    throw new Error(await extractApiError(res, `Failed to roll back application (${res.status})`));
  }
  return (await res.json()) as ProjectAppUpgradeResponse;
}

/** Detaches the bound application via POST /api/v1/projects/{id}/app/detach. */
export async function detachProjectApp(
  projectId: string,
  expectedRevision: number
): Promise<ProjectAppDetachResponse> {
  const res = await apiFetch(`/api/v1/projects/${encodeURIComponent(projectId)}/app/detach`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ expectedRevision }),
  });
  if (!res.ok) {
    throw new Error(await extractApiError(res, `Failed to detach application (${res.status})`));
  }
  return (await res.json()) as ProjectAppDetachResponse;
}
