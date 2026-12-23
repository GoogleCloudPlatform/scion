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
 * Hub API client and shared types for portable project template bundles
 * (ptone/scion#1174, P5/P6).
 */

import { apiFetch, extractApiError, parseApiError } from './api.js';
import type { Project } from '../shared/types.js';

export type BundleItemMode = 'full' | 'declaration' | 'excluded';

export interface BundleSelection {
  include?: string[];
  exclude?: string[];
}

export interface BundleAuthor {
  name: string;
  url?: string;
}

export interface BundleRequirements {
  minScionVersion?: string;
  globalTemplates?: string[];
  globalHarnessConfigs?: string[];
  skills?: string[];
  profiles?: string[];
  integrations?: string[];
}

export interface InventoryItem {
  id: string;
  kind: string;
  slug: string;
  name?: string;
  description?: string;
  mode: BundleItemMode;
  defaultSelected: boolean;
  selected: boolean;
  reason?: string;
  warnings?: string[];
  dependsOn?: string[];
  fileCount?: number;
}

export interface ExportMetadataDefaults {
  name: string;
  displayName?: string;
  description?: string;
}

export interface ExportInventory {
  items: InventoryItem[];
  requirements?: BundleRequirements;
  metadataDefaults: ExportMetadataDefaults;
  warnings?: string[];
}

export interface ExportMetadataOverride {
  name?: string;
  displayName?: string;
  version?: string;
  description?: string;
  authors?: BundleAuthor[];
  license?: string;
  homepage?: string;
  tags?: string[];
  integrations?: string[];
}

export interface ExportProjectRequest {
  metadata?: ExportMetadataOverride;
  selection?: BundleSelection;
  manifestOnly?: boolean;
}

export interface ExportArchiveResult {
  blob: Blob;
  filename: string;
  digest: string;
}

export interface ExportManifestResult {
  yaml: string;
  digest: string;
}

export interface ApplicationImportOptions {
  bind?: boolean;
  sourceKind?: string;
}

export interface PlannedApplication {
  mountName: string;
  pathOnPath: boolean;
  binFiles?: string[];
  scriptFiles?: string[];
  binaryPaths?: string[];
  hasBinaries?: boolean;
  fileCount?: number;
  totalBytes?: number;
}

export interface ImportRequest {
  dryRun?: boolean;
  sourceUrl?: string;
  name?: string;
  slug?: string;
  asTemplate?: boolean;
  gitRemote?: string;
  workspaceMode?: string;
  selection?: BundleSelection;
  resolutions?: Record<string, string>;
  acknowledgeExecutableContent?: boolean;
  expectedDigest?: string;
  expectedSourceCommit?: string;
  application?: ApplicationImportOptions;
}

export interface ManifestSummary {
  apiVersion: string;
  name: string;
  displayName?: string;
  version?: string;
  description?: string;
  authors?: BundleAuthor[];
  license?: string;
  homepage?: string;
  tags?: string[];
  templateCount: number;
  harnessConfigCount?: number;
  skillCount?: number;
  skillInjectionCount?: number;
  envVarCount?: number;
  requiredSecretCount?: number;
  hasPreStartHook?: boolean;
}

export interface PlanItem {
  id: string;
  kind: string;
  slug: string;
  name?: string;
  description?: string;
  mode?: string;
  fileCount?: number;
}

export interface PlanAcknowledgement {
  itemId: string;
  kind: string;
  title: string;
  description?: string;
  script?: string;
  sha256?: string;
  files?: string[];
}

export interface ChecklistItem {
  kind: string;
  key: string;
  secretType?: string;
  target?: string;
  description?: string;
  alternativeEnvKeys?: string[];
}

export interface PlanConflict {
  itemId: string;
  kind: string;
  slug: string;
  reason: string;
  options?: string[];
}

export interface PlanViolation {
  itemId?: string;
  code: string;
  message: string;
}

export interface BundleWorkspaceSpec {
  mode?: string;
  gitRemote?: string;
  defaultBranch?: string;
}

export interface BundleProjectSpec {
  workspace?: BundleWorkspaceSpec;
  sharedDirs?: Array<{ name: string; readOnly?: boolean; inWorkspace?: boolean }>;
  labels?: Record<string, string>;
}

export interface ImportPlan {
  digest: string;
  snapshotDigest?: string;
  sourceCommit?: string;
  name: string;
  slug: string;
  manifest: ManifestSummary;
  application?: PlannedApplication;
  readme?: string;
  project?: BundleProjectSpec;
  settings?: Record<string, unknown>;
  requirements?: BundleRequirements;
  items: PlanItem[];
  acknowledgements?: PlanAcknowledgement[];
  checklist?: ChecklistItem[];
  conflicts?: PlanConflict[];
  warnings?: string[];
  violations?: PlanViolation[];
}

export interface ProjectImportResponse {
  project: Project;
  digest: string;
  snapshotDigest?: string;
  sourceCommit?: string;
  checklist?: ChecklistItem[];
  warnings?: string[];
}

export interface ProjectImportChecklistResponse {
  checklist: ChecklistItem[];
}

/** Provenance annotation keys written by the Hub import executor. */
export const BUNDLE_PROVENANCE_ANNOTATIONS = {
  name: 'scion.io/bundle-name',
  version: 'scion.io/bundle-version',
  digest: 'scion.io/bundle-digest',
  source: 'scion.io/bundle-source',
  importedAt: 'scion.io/bundle-imported-at',
  requirements: 'scion.io/bundle-requirements',
} as const;

const BUNDLE_SLUG_RE = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/;
export const MAX_BUNDLE_SLUG_LENGTH = 63;

/** Checks whether a string contains ASCII/C1 control characters rejected by the Hub. */
function hasControlChars(value: string): boolean {
  for (let i = 0; i < value.length; i++) {
    const code = value.charCodeAt(i);
    if (code < 0x20 || code === 0x7f || (code >= 0x80 && code <= 0x9f)) {
      return true;
    }
  }
  return false;
}

/** Validates a remote bundle sourceUrl before sending it to POST /api/v1/projects/import. */
export function validateImportSourceUrl(value: string): string | null {
  const trimmed = value.trim();
  if (!trimmed) {
    return 'Enter a remote bundle URL.';
  }
  if (hasControlChars(trimmed)) {
    return 'URL must not contain control characters.';
  }
  if (trimmed.startsWith(':')) {
    return trimmed.length > 1
      ? null
      : 'Enter a valid rclone remote URI (for example :gcs:bucket/path).';
  }
  if (trimmed.startsWith('http://') || trimmed.startsWith('https://')) {
    try {
      const parsed = new URL(trimmed);
      if (!parsed.hostname) {
        return 'Enter a valid http:// or https:// URL.';
      }
      return null;
    } catch {
      return 'Enter a valid http:// or https:// URL.';
    }
  }
  return 'URL must start with https://, http://, or an rclone remote (:provider:path).';
}

/** Formats a commit SHA as its first 12 characters for compact display. */
export function shortCommit(commit: string | undefined): string {
  if (!commit) return '';
  return commit.trim().slice(0, 12);
}

/** Validates a bundle metadata.name or conflict-rename slug. */
export function validateBundleSlug(value: string): string | null {
  const trimmed = value.trim();
  if (!trimmed) {
    return 'Name is required.';
  }
  if (trimmed.length > MAX_BUNDLE_SLUG_LENGTH) {
    return `Must be at most ${MAX_BUNDLE_SLUG_LENGTH} characters.`;
  }
  if (!BUNDLE_SLUG_RE.test(trimmed)) {
    return 'Use lowercase letters, digits, and hyphens only (must start and end with a letter or digit).';
  }
  return null;
}

/** Formats a sha256 digest as `sha256:<first 12 hex>` for display. */
export function shortDigest(digest: string | undefined): string {
  if (!digest) return '';
  const clean = digest.startsWith('sha256:') ? digest.slice('sha256:'.length) : digest;
  return `sha256:${clean.slice(0, 12)}`;
}

/** Builds a default download filename matching the Hub's bundleExportFilename. */
export function defaultBundleFilename(name: string, version?: string): string {
  const base = name.trim() || 'project';
  const ver = (version ?? '').trim().replace(/[^a-zA-Z0-9._-]/g, '');
  return ver ? `${base}-${ver}.scion-project.tgz` : `${base}.scion-project.tgz`;
}

function parseContentDispositionFilename(header: string | null): string | null {
  if (!header) return null;
  const quoted = /filename="([^"]+)"/i.exec(header);
  if (quoted?.[1]) return quoted[1];
  const bare = /filename=([^\s;]+)/i.exec(header);
  return bare?.[1] ?? null;
}

/** Fetches the export inventory for a project, optionally filtered by selection. */
export async function fetchExportInventory(
  projectId: string,
  selection?: BundleSelection
): Promise<ExportInventory> {
  const params = new URLSearchParams();
  if (selection?.include) {
    for (const id of selection.include) {
      params.append('include', id);
    }
  }
  if (selection?.exclude) {
    for (const id of selection.exclude) {
      params.append('exclude', id);
    }
  }
  const qs = params.toString();
  const url = `/api/v1/projects/${encodeURIComponent(projectId)}/export-inventory${qs ? `?${qs}` : ''}`;
  const res = await apiFetch(url);
  if (!res.ok) {
    throw new Error(await extractApiError(res, `Failed to load export inventory (${res.status})`));
  }
  return (await res.json()) as ExportInventory;
}

/** Downloads a `.scion-project.tgz` archive from POST /api/v1/projects/{id}/export. */
export async function exportProjectArchive(
  projectId: string,
  req: ExportProjectRequest
): Promise<ExportArchiveResult> {
  const res = await apiFetch(`/api/v1/projects/${encodeURIComponent(projectId)}/export`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ ...req, manifestOnly: false }),
  });
  if (!res.ok) {
    throw new Error(await extractApiError(res, `Failed to export project (${res.status})`));
  }
  const blob = await res.blob();
  const digest = res.headers.get('X-Scion-Bundle-Digest') ?? '';
  const filename =
    parseContentDispositionFilename(res.headers.get('Content-Disposition')) ??
    defaultBundleFilename(req.metadata?.name ?? 'project', req.metadata?.version);
  return { blob, filename, digest };
}

/** Fetches the read-only YAML manifest preview via manifestOnly: true. */
export async function exportProjectManifest(
  projectId: string,
  req: ExportProjectRequest
): Promise<ExportManifestResult> {
  const res = await apiFetch(`/api/v1/projects/${encodeURIComponent(projectId)}/export`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ ...req, manifestOnly: true }),
  });
  if (!res.ok) {
    throw new Error(await extractApiError(res, `Failed to render manifest (${res.status})`));
  }
  const yaml = await res.text();
  const digest = res.headers.get('X-Scion-Bundle-Digest') ?? '';
  return { yaml, digest };
}

export interface ProjectImportErrorDetails {
  violations?: PlanViolation[];
  conflicts?: PlanConflict[];
  acknowledgements?: PlanAcknowledgement[];
}

export interface ProjectImportErrorItem {
  itemId?: string;
  message: string;
}

/**
 * Structured error thrown when POST /api/v1/projects/import rejects a bundle
 * with HTTP 422 / 409 details (violations, conflicts, acknowledgements).
 */
export class ProjectImportError extends Error {
  readonly code: string;
  readonly violations: PlanViolation[];
  readonly conflicts: PlanConflict[];
  readonly acknowledgements: PlanAcknowledgement[];

  constructor(message: string, code = '', details: ProjectImportErrorDetails = {}) {
    super(message);
    this.name = 'ProjectImportError';
    this.code = code;
    this.violations = details.violations ?? [];
    this.conflicts = details.conflicts ?? [];
    this.acknowledgements = details.acknowledgements ?? [];
  }
}

/**
 * Extracts human-readable detail items from a {@link ProjectImportError} for
 * inline rendering alongside the summary message.
 */
export function formatProjectImportErrorItems(err: unknown): ProjectImportErrorItem[] {
  if (!(err instanceof ProjectImportError)) return [];
  const items: ProjectImportErrorItem[] = [];
  for (const v of err.violations) {
    items.push({ ...(v.itemId ? { itemId: v.itemId } : {}), message: v.message });
  }
  for (const c of err.conflicts) {
    items.push({ itemId: c.itemId, message: c.reason });
  }
  for (const a of err.acknowledgements) {
    items.push({
      itemId: a.itemId,
      message: `${a.title || a.itemId} requires acknowledgement`,
    });
  }
  return items;
}

function parseViolations(raw: unknown): PlanViolation[] {
  if (!Array.isArray(raw)) return [];
  const out: PlanViolation[] = [];
  for (const entry of raw) {
    if (!entry || typeof entry !== 'object') continue;
    const rec = entry as Record<string, unknown>;
    if (typeof rec.message !== 'string' || !rec.message) continue;
    out.push({
      ...(typeof rec.itemId === 'string' && rec.itemId ? { itemId: rec.itemId } : {}),
      code: typeof rec.code === 'string' ? rec.code : '',
      message: rec.message,
    });
  }
  return out;
}

function parseConflicts(raw: unknown): PlanConflict[] {
  if (!Array.isArray(raw)) return [];
  const out: PlanConflict[] = [];
  for (const entry of raw) {
    if (!entry || typeof entry !== 'object') continue;
    const rec = entry as Record<string, unknown>;
    if (typeof rec.itemId !== 'string' || typeof rec.reason !== 'string' || !rec.reason) continue;
    out.push({
      itemId: rec.itemId,
      kind: typeof rec.kind === 'string' ? rec.kind : '',
      slug: typeof rec.slug === 'string' ? rec.slug : '',
      reason: rec.reason,
      ...(Array.isArray(rec.options)
        ? { options: rec.options.filter((o): o is string => typeof o === 'string') }
        : {}),
    });
  }
  return out;
}

function parseAcknowledgements(raw: unknown): PlanAcknowledgement[] {
  if (!Array.isArray(raw)) return [];
  const out: PlanAcknowledgement[] = [];
  for (const entry of raw) {
    if (!entry || typeof entry !== 'object') continue;
    const rec = entry as Record<string, unknown>;
    if (typeof rec.itemId !== 'string' || !rec.itemId) continue;
    out.push({
      itemId: rec.itemId,
      kind: typeof rec.kind === 'string' ? rec.kind : '',
      title: typeof rec.title === 'string' ? rec.title : rec.itemId,
      ...(typeof rec.description === 'string' ? { description: rec.description } : {}),
      ...(typeof rec.script === 'string' ? { script: rec.script } : {}),
      ...(typeof rec.sha256 === 'string' ? { sha256: rec.sha256 } : {}),
      ...(Array.isArray(rec.files)
        ? { files: rec.files.filter((f): f is string => typeof f === 'string') }
        : {}),
    });
  }
  return out;
}

async function throwImportApiError(res: Response, fallback: string): Promise<never> {
  const info = await parseApiError(res, fallback);
  const guidance = info.details?.guidance;
  const message =
    typeof guidance === 'string' && guidance ? `${info.message} — ${guidance}` : info.message;
  throw new ProjectImportError(message, info.code, {
    violations: parseViolations(info.details?.violations),
    conflicts: parseConflicts(info.details?.conflicts),
    acknowledgements: parseAcknowledgements(info.details?.acknowledgements),
  });
}

/** Runs a dry-run inspection against POST /api/v1/projects/import for an uploaded archive. */
export async function dryRunImportBundle(file: File, req: ImportRequest): Promise<ImportPlan> {
  const { sourceUrl: _sourceUrl, expectedSourceCommit: _expectedSourceCommit, ...uploadReq } = req;
  const form = new FormData();
  form.append('request', JSON.stringify({ ...uploadReq, dryRun: true }));
  form.append('bundle', file, file.name);
  const res = await apiFetch('/api/v1/projects/import', {
    method: 'POST',
    body: form,
  });
  if (!res.ok) {
    await throwImportApiError(res, `Failed to inspect template bundle (${res.status})`);
  }
  return (await res.json()) as ImportPlan;
}

/** Runs a dry-run inspection against POST /api/v1/projects/import for a remote bundle URL. */
export async function dryRunImportBundleFromUrl(
  sourceUrl: string,
  req: ImportRequest
): Promise<ImportPlan> {
  const res = await apiFetch('/api/v1/projects/import', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ ...req, sourceUrl: sourceUrl.trim(), dryRun: true }),
  });
  if (!res.ok) {
    await throwImportApiError(res, `Failed to inspect remote template bundle (${res.status})`);
  }
  return (await res.json()) as ImportPlan;
}

/** Executes a real import against POST /api/v1/projects/import for an uploaded archive. */
export async function executeImportBundle(
  file: File,
  req: ImportRequest
): Promise<ProjectImportResponse> {
  const { sourceUrl: _sourceUrl, expectedSourceCommit: _expectedSourceCommit, ...uploadReq } = req;
  const form = new FormData();
  form.append('request', JSON.stringify({ ...uploadReq, dryRun: false }));
  form.append('bundle', file, file.name);
  const res = await apiFetch('/api/v1/projects/import', {
    method: 'POST',
    body: form,
  });
  if (!res.ok) {
    await throwImportApiError(res, `Failed to import template bundle (${res.status})`);
  }
  return (await res.json()) as ProjectImportResponse;
}

/** Runs a JSON dry-run inspection for a git-backed Scion Application. */
export async function dryRunImportApplication(req: ImportRequest): Promise<ImportPlan> {
  const res = await apiFetch('/api/v1/projects/import', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ ...req, dryRun: true }),
  });
  if (!res.ok) {
    await throwImportApiError(res, `Failed to inspect application source (${res.status})`);
  }
  return (await res.json()) as ImportPlan;
}

/** Executes a JSON project creation bound to a git-backed Scion Application. */
export async function executeImportApplication(req: ImportRequest): Promise<ProjectImportResponse> {
  const res = await apiFetch('/api/v1/projects/import', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ ...req, dryRun: false }),
  });
  if (!res.ok) {
    await throwImportApiError(res, `Failed to install application (${res.status})`);
  }
  return (await res.json()) as ProjectImportResponse;
}

/** Executes a real import against POST /api/v1/projects/import for a remote bundle URL. */
export async function executeImportBundleFromUrl(
  sourceUrl: string,
  req: ImportRequest
): Promise<ProjectImportResponse> {
  const res = await apiFetch('/api/v1/projects/import', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ ...req, sourceUrl: sourceUrl.trim(), dryRun: false }),
  });
  if (!res.ok) {
    await throwImportApiError(res, `Failed to import remote template bundle (${res.status})`);
  }
  return (await res.json()) as ProjectImportResponse;
}

/** Fetches the stateless post-import checklist for an imported project. */
export async function fetchImportChecklist(projectId: string): Promise<ChecklistItem[]> {
  const res = await apiFetch(`/api/v1/projects/${encodeURIComponent(projectId)}/import-checklist`);
  if (!res.ok) {
    throw new Error(await extractApiError(res, `Failed to load setup checklist (${res.status})`));
  }
  const data = (await res.json()) as ProjectImportChecklistResponse;
  return Array.isArray(data.checklist) ? data.checklist : [];
}
