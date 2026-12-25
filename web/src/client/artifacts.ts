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
 * Artifact API types and helpers.
 *
 * Mirrors the hub's /api/v1/artifacts responses (pkg/artifacts/api.go).
 */

import { apiFetch, extractApiError } from './api.js';
import { wakeOfferFromErrorBody } from './wake-offer.js';
import type { WakeOffer } from './wake-offer.js';
import { withDownloadParam } from '../utils/download-url.js';

export { ATTACHMENT_ARTIFACTS_FLAG } from '../utils/feature-flags.js';

export interface ArtifactFile {
  path: string;
  size: number;
  sha256: string;
  mediaType: string;
  /** "remote" for an image the hub fetched when the version was published. */
  origin?: string;
  /** For a remote image: the URL the entry referenced. */
  sourceUrl?: string;
  /** For a remote image: "ok" or "failed". */
  fetchStatus?: string;
}

export interface ArtifactVersion {
  seq: number;
  ref: string;
  kind: string;
  entryPath: string;
  note?: string;
  totalBytes: number;
  fileCount: number;
  createdByKind?: string;
  createdByRef?: string;
  createdAt: string;
  state: string;
  files: ArtifactFile[];
  /**
   * Attachment id this version was published from by reference, omitted for
   * ordinary publishes (ptone/scion#4599).
   */
  sourceAttachmentId?: string;
  /**
   * Message id the source attachment was sent in, populated only when the
   * viewer may read that message.
   */
  sourceMessageId?: string;
  /**
   * Chat conversation key (topic/thread id or `dm:...`) of the source message,
   * populated only under the same viewer gate as `sourceMessageId`.
   */
  sourceConversationKey?: string;
  /**
   * Owning project id of a project-thread source message (absent for DMs),
   * populated only under the same viewer gate as `sourceMessageId`.
   */
  sourceProjectId?: string;
}

export interface Artifact {
  id: string;
  ref: string;
  scopeKind: string;
  scopeRef: string;
  ownerKind: string;
  ownerRef: string;
  key?: string;
  title: string;
  currentSeq: number;
  /** When the artifact expires and is deleted; absent when kept until deleted. */
  expiresAt?: string;
  createdAt: string;
  updatedAt: string;
  /**
   * The hub found the artifact's owner gone (a deleted agent or user;
   * ptone/scion#4529). The artifact is otherwise unchanged.
   */
  ownerDeleted?: boolean;
  /** Most recent ownership transfer, omitted when never transferred. */
  formerOwnerKind?: string;
  formerOwnerRef?: string;
  transferredAt?: string;
}

export interface ArtifactResponse {
  artifact: Artifact;
  version?: ArtifactVersion;
  warnings?: string[];
  /** On a GET: the caller may share and change the artifact. */
  canManage?: boolean;
  /** On a GET: the caller may publish new versions of any kind (edit, upload, review). */
  canPublish?: boolean;
  /**
   * On a GET: the caller may publish reviews only, through a review grant
   * (ptone/scion#4538). Never set with canPublish.
   */
  canReview?: boolean;
  /**
   * On a GET: the caller may share the artifact: canManage, or a steward of
   * an artifact owned by an agent (design D25, ptone/scion#5144), who may
   * change its expiry, revoke its links, remove grants and delete it, but
   * not give admin access or move it.
   */
  canShare?: boolean;
  /**
   * On a GET, for a steward without canManage: the steward clause,
   * "project_owner" or "delegator".
   */
  shareAuthority?: string;
  /**
   * On a GET: the caller may delete the artifact: the decision DELETE makes
   * for the same request (the owner, an admin grantee, a steward, or an
   * owner or admin of its home project).
   */
  canRetire?: boolean;
  /**
   * On a GET: true when hub.artifacts_transfer is on, the owner is an agent,
   * the caller holds a steward authority with a session or dev credential, and
   * the live-owner rule passes. Advisory only; POST /{id}/transfer decides
   * again.
   */
  canTransfer?: boolean;
  /**
   * On a GET: the artifact's home project was deleted. Advisory: absent when
   * the hub cannot tell.
   */
  scopeDeleted?: boolean;
  /**
   * On a GET, only while the hub's zip download is on (ptone/scion#7106):
   * whether the version's files can be downloaded as one zip.
   */
  archive?: ArtifactArchive;
  /**
   * On a finalized review of an agent-owned artifact whose owner was
   * suspended (ptone/scion#8946): whether the agent is being woken, was
   * woken, or remains suspended.
   */
  reviewDelivery?: ReviewDeliveryInfo;
  /**
   * On a GET of the artifact or one of its versions while
   * hub.artifacts_review_requests or hub.artifacts_review_drafts is enabled
   * (ptone/scion#9296): viewer-specific review request and draft state.
   * Omitted while both experiments are off.
   */
  reviewState?: ReviewStateInfo;
}

/** Summary of the caller's saved review draft on an artifact (no body or note). */
export interface ReviewDraftSummary {
  base: number;
  savedAt: string;
}

/** Viewer-specific review state on ArtifactResponse (pkg/artifacts/api.go). */
export interface ReviewStateInfo {
  reviewOnLatest?: boolean;
  requestedOfMe?: ReviewRequestInfo | null;
  myDraft?: ReviewDraftSummary | null;
  draftsInProgress?: number;
}

/** A reviewer or requester principal in review-request responses. */
export interface ReviewRequestPrincipal {
  kind?: string;
  ref: string;
  displayName?: string;
}

/** Lifecycle state of an artifact review request (pkg/artifacts/store_review_requests.go). */
export type ReviewRequestState = 'open' | 'fulfilled' | 'dismissed' | 'withdrawn' | 'expired';

/** One artifact review request (pkg/artifacts/api.go). */
export interface ReviewRequestInfo {
  id: string;
  reviewer: ReviewRequestPrincipal;
  requester: ReviewRequestPrincipal;
  requestedSeq: number;
  note?: string;
  access: string;
  state: ReviewRequestState;
  responseNote?: string;
  resolvedSeq?: number;
  resolvedKind?: 'publish' | 'review';
  createdAt: string;
  remindedAt?: string;
  resolvedAt?: string;
  /** Publisher view only (open requests): whether the reviewer can still review. */
  reviewerCanReview?: boolean;
  /** Publisher view only (open requests, drafts gate on): reviewer holds a saved draft. */
  inDraft?: boolean;
}

/** Response of GET /api/v1/artifacts/{id}/review-requests. */
export interface ListReviewRequestsResponse {
  requests: ReviewRequestInfo[];
  /** "all" for callers who can publish; "self" for other readable callers. */
  scope?: 'all' | 'self';
}

/** Response of POST /api/v1/artifacts/{id}/review-requests/{rid}/withdraw. */
export interface WithdrawReviewRequestResponse {
  request: ReviewRequestInfo;
}

/** Hub error code when POST /grants with notify+review is refused while requests are enabled. */
export const CODE_USE_REVIEW_REQUESTS = 'use_review_requests';

/** Per-reviewer outcome returned by POST /api/v1/artifacts/{id}/review-requests. */
export type ReviewRequestOutcome = 'created' | 'reminded' | 'unchanged' | 'refused';

/** Body of POST /api/v1/artifacts/{id}/review-requests. */
export interface CreateReviewRequestsBody {
  reviewers: string[];
  note?: string;
}

/** One per-reviewer result inside CreateReviewRequestsResponse. */
export interface ReviewRequestResult {
  reviewer: string;
  outcome: ReviewRequestOutcome;
  code?: string;
  access?: string;
  request?: ReviewRequestInfo;
  notified: boolean;
  notifySkipped?: string;
}

/** Response of POST /api/v1/artifacts/{id}/review-requests. */
export interface CreateReviewRequestsResponse {
  requests: ReviewRequestResult[];
}

/** Body of POST /api/v1/artifacts/{id}/review-request/dismiss. */
export interface DismissReviewRequestBody {
  note?: string;
}

/** Response of POST /api/v1/artifacts/{id}/review-request/dismiss. */
export interface DismissReviewRequestResponse {
  request: ReviewRequestInfo;
  authorNotified: boolean;
}

/** Maximum reviewers accepted in one POST /review-requests call. */
export const MAX_REVIEW_REQUEST_REVIEWERS = 10;

/** Maximum Unicode runes accepted in a review-request or dismiss note. */
export const MAX_REVIEW_REQUEST_NOTE_RUNES = 1000;

/** Counts Unicode code points (runes), matching Go's utf8.RuneCountInString. */
export function countRunes(s: string): number {
  return [...s].length;
}

/** Human-readable explanation for a per-reviewer refusal code. */
export function reviewRequestRefusalText(code?: string): string {
  switch (code) {
    case 'reviewer_cannot_review':
      return 'Cannot review this artifact';
    case 'reviewer_unavailable':
      return 'Reviewer unavailable';
    case 'request_closed':
      return 'Request already closed';
    case 'too_many_grants':
      return 'Artifact has reached the maximum number of grants';
    case 'unavailable':
      return 'Temporarily unavailable — try again';
    case CODE_USE_REVIEW_REQUESTS:
      return 'Use Request review instead of Share with notify';
    default:
      return code ? `Refused (${code})` : 'Refused';
  }
}

export type ReviewDeliveryStatus =
  | 'auto_waking'
  | 'woken'
  | 'waking'
  | 'suspended'
  | 'wake_refused'
  | 'wake_failed';

export interface ReviewDeliveryInfo {
  status: ReviewDeliveryStatus;
  agentId?: string;
  agentSlug?: string;
  message?: string;
}

/** ArtifactResponse.archive: the hub's answer for the version's zip download. */
export interface ArtifactArchive {
  available: boolean;
  /** Why the zip is not available: "too_large" or "unsupported_name". */
  reason?: string;
}

/** GET /api/v1/artifacts/{id}/versions: ready versions, newest first, without files. */
export interface VersionListResponse {
  versions: ArtifactVersion[];
  /**
   * Versions of the same page that stopped being pending without becoming
   * ready (ptone/scion#4577): only their number, state, reason code and the
   * time their number was taken.
   */
  discarded?: DiscardedVersion[];
  nextBefore?: number;
}

/** A discarded version as GET .../versions lists it. */
export interface DiscardedVersion {
  seq: number;
  state: string;
  /** unmarked_changes, stale_review, newer_publish_pending, expired or discarded. */
  reason: string;
  /** When the version number was taken. */
  createdAt: string;
}

/** Describes a discarded version's reason code for people. */
export function discardReasonText(reason: string): string {
  switch (reason) {
    case 'unmarked_changes':
      return 'the review changed text outside its marks';
    case 'stale_review':
      return 'the review was of an older version';
    case 'newer_publish_pending':
      return 'a newer version was being published';
    case 'expired':
      return 'the upload was not finished in time';
    default:
      return 'no reason recorded';
  }
}

/** POST /api/v1/artifacts/{id}/versions/{seq}/view. */
export interface ViewResponse {
  url: string;
  /**
   * Absolute view URL on the hub's content host, present only when
   * server.hub.content_url is configured and in effect.
   */
  viewUrl?: string;
  expiresAt: string;
  remoteImages?: boolean;
}

/** One file of a publish manifest. */
export interface ManifestFile {
  path: string;
  size: number;
  sha256: string;
}

/** Body of POST /api/v1/artifacts and POST /api/v1/artifacts/{id}/versions. */
export interface CreateVersionRequest {
  title?: string;
  key?: string;
  scope?: string;
  kind?: 'publish' | 'review';
  entry: string;
  note?: string;
  files: ManifestFile[];
  /** Publish even when reviews of the current version are open. */
  force?: boolean;
}

/** Answer to a request that created a pending version. */
export interface PendingVersionResponse {
  artifact: Artifact;
  version: ArtifactVersion;
  upload: { required: string[] };
  /** Notes about the create that did not fail it (a forced publish). */
  warnings?: string[];
}

/** Remote image rows the hub adds to a version; not part of what was published. */
export function isRemoteFile(f: ArtifactFile): boolean {
  return f.origin === 'remote';
}

/**
 * Parses an artifact page path: /projects/{p}/artifacts/{id}[/v/{seq}].
 * Returns null for anything else.
 */
export function parseArtifactPagePath(
  path: string
): { projectId: string; id: string; seq: number } | null {
  const m = path.match(
    /^\/projects\/([^/]+)\/artifacts\/([^/?#]+)(?:\/v\/([1-9][0-9]{0,8}))?\/?(?:[?#].*)?$/
  );
  if (!m) return null;
  try {
    return {
      projectId: decodeURIComponent(m[1]),
      id: decodeURIComponent(m[2]),
      seq: m[3] ? Number(m[3]) : 0,
    };
  } catch {
    return null;
  }
}

/** Hex SHA-256 of a blob, as the hub's manifest expects. */
export async function sha256Hex(data: Blob): Promise<string> {
  const digest = await crypto.subtle.digest('SHA-256', await data.arrayBuffer());
  return Array.from(new Uint8Array(digest), (b) => b.toString(16).padStart(2, '0')).join('');
}

/** How the artifact page renders an entry file. */
export type ArtifactRenderer = 'markdown' | 'text' | 'image' | 'html' | 'download';

/** Text media types that are not text/*. */
const TEXT_APPLICATION_TYPES = new Set([
  'application/json',
  'application/yaml',
  'application/toml',
  'application/xml',
]);

/**
 * Raster image types rendered with <img>. SVG is excluded: the hub serves
 * it as an attachment.
 */
const IMAGE_TYPES = new Set(['image/png', 'image/jpeg', 'image/gif', 'image/webp']);

/** Picks the renderer for a file's media type. */
export function rendererFor(mediaType: string): ArtifactRenderer {
  const mt = mediaType.toLowerCase();
  if (mt === 'text/markdown') return 'markdown';
  if (IMAGE_TYPES.has(mt)) return 'image';
  if (mt === 'text/html') return 'html';
  if (mt.startsWith('text/') || TEXT_APPLICATION_TYPES.has(mt)) return 'text';
  return 'download';
}

/**
 * URL of a file of an artifact. seq 0 means the current version. stream
 * asks the hub to serve the bytes itself instead of redirecting to object
 * storage, which fetch() needs because the redirect is cross-origin.
 */
/** Percent-encodes each segment of a slash-separated file path. */
function encodePath(path: string): string {
  return path
    .split('/')
    .map((seg) => encodeURIComponent(seg))
    .join('/');
}

export function artifactFileUrl(id: string, seq: number, path: string, stream = false): string {
  const encodedPath = encodePath(path);
  const version = seq > 0 ? `/versions/${seq}` : '';
  const query = stream ? '?stream=1' : '';
  return `/api/v1/artifacts/${encodeURIComponent(id)}${version}/files/${encodedPath}${query}`;
}

/**
 * URL that forces a file download (Content-Disposition: attachment) for every
 * media type, including types the browser would otherwise show inline and
 * cross-origin object-storage redirects where the HTML download attribute is
 * ignored (ptone/scion#8958).
 */
export function artifactDownloadUrl(id: string, seq: number, path: string): string {
  return withDownloadParam(artifactFileUrl(id, seq, path));
}

/** The zip of every file of version seq (ptone/scion#7106). */
export function artifactArchiveUrl(id: string, seq: number): string {
  return `/api/v1/artifacts/${encodeURIComponent(id)}/versions/${seq}/archive`;
}

/**
 * Media types the hub serves with Content-Disposition: inline (mirrors
 * inlineSafe in pkg/artifacts/media.go). The browser displays these rather
 * than downloading them, so the page offers "Open raw" for them and
 * "Download" for everything else.
 */
const INLINE_TYPES = new Set([
  'text/plain',
  'text/markdown',
  'text/csv',
  'text/tab-separated-values',
  'application/json',
  'application/yaml',
  'application/toml',
  'image/png',
  'image/jpeg',
  'image/gif',
  'image/webp',
]);

/** Reports whether the hub serves a media type inline. */
export function isInlineType(mediaType: string): boolean {
  return INLINE_TYPES.has(mediaType.toLowerCase());
}

/** The last segment of a file path, for download file names. */
export function baseName(path: string): string {
  const i = path.lastIndexOf('/');
  return i >= 0 ? path.slice(i + 1) : path;
}

/** Formats a byte count for display. */
export function formatBytes(n: number): string {
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KiB`;
  return `${(n / (1024 * 1024)).toFixed(1)} MiB`;
}

/** Largest text file the page renders inline. */
export const MAX_INLINE_TEXT_BYTES = 4 * 1024 * 1024;

// ────────────────────────────────────────────────────────────
// API calls
// ────────────────────────────────────────────────────────────

async function okJSON<T>(res: Response): Promise<T> {
  if (!res.ok) {
    throw new Error(await extractApiError(res, `HTTP ${res.status}`));
  }
  return (await res.json()) as T;
}

function artifactPath(id: string): string {
  return `/api/v1/artifacts/${encodeURIComponent(id)}`;
}

/** One page of the artifacts homed in a project that the caller can read. */
export async function listProjectArtifacts(
  projectId: string,
  opts: {
    q?: string;
    cursor?: string;
    limit?: number;
    signal?: AbortSignal;
  } = {}
): Promise<ArtifactListResponse> {
  const params = new URLSearchParams({ mine: '1', scope: projectId });
  if (opts.q) params.set('q', opts.q);
  if (opts.cursor) params.set('cursor', opts.cursor);
  if (opts.limit) params.set('limit', String(opts.limit));
  return okJSON(
    await apiFetch(`/api/v1/artifacts?${params.toString()}`, { signal: opts.signal ?? null })
  );
}

// ---------------------------------------------------------------------------
// Where the caller may publish (the hub Artifacts page's New artifact,
// ptone/scion#5477)
// ---------------------------------------------------------------------------

/** The hub's global project's slug (pkg/hub globalProjectSlug). */
export const GLOBAL_PROJECT_SLUG = 'global';

/** A project offered as the home of a new artifact. */
export interface ProjectChoice {
  id: string;
  name: string;
  slug: string;
}

/** Projects requested per page when listing the projects the caller can see. */
const READABLE_PROJECTS_PAGE = 200;
/** Pages followed at most: the list stops at this many projects. */
const READABLE_PROJECTS_MAX_PAGES = 10;
/** The most projects listReadableProjects returns. */
export const READABLE_PROJECTS_CAP = READABLE_PROJECTS_PAGE * READABLE_PROJECTS_MAX_PAGES;
/** canCreate checks in flight at once. */
export const PUBLISH_CHECK_CONCURRENCY = 6;

/** The projects the caller can see, and whether the list stopped at the cap. */
export interface ReadableProjects {
  projects: ProjectChoice[];
  truncated: boolean;
}

interface ProjectsPage {
  projects?: Array<{ id: string; name?: string; slug?: string }>;
  nextCursor?: string;
}

function toChoices(page: ProjectsPage): ProjectChoice[] {
  return (page.projects ?? [])
    .filter((p) => !!p.id)
    .map((p) => ({ id: p.id, name: p.name || p.slug || p.id, slug: p.slug ?? '' }));
}

/**
 * The hub's global project, when it exists and the caller can see it: one
 * exact lookup by slug (GET /api/v1/projects?slug=global), so it never
 * depends on paging. The project list is newest first, and global, made
 * when the hub starts, is among the oldest.
 */
export async function findGlobalProject(signal?: AbortSignal): Promise<ProjectChoice | null> {
  const params = new URLSearchParams({ slug: GLOBAL_PROJECT_SLUG, limit: '1' });
  const page = await okJSON<ProjectsPage>(
    await apiFetch(`/api/v1/projects?${params.toString()}`, { signal: signal ?? null })
  );
  return toChoices(page).find((p) => p.slug === GLOBAL_PROJECT_SLUG) ?? null;
}

/**
 * The projects the caller can see (GET /api/v1/projects, paged), by name,
 * leaving out the project with id skip. Not mine=true: on the hub that
 * means projects the caller owns, and a member may publish too
 * (agent-create.ts has the same note). canCreate decides; over-listing only
 * costs checks. The list stops at READABLE_PROJECTS_CAP projects and says
 * so (truncated).
 */
export async function listReadableProjects(
  opts: { skip?: string | undefined; signal?: AbortSignal | undefined } = {}
): Promise<ReadableProjects> {
  const out: ProjectChoice[] = [];
  let cursor = '';
  for (let page = 0; page < READABLE_PROJECTS_MAX_PAGES; page++) {
    const params = new URLSearchParams({ limit: String(READABLE_PROJECTS_PAGE) });
    if (cursor) params.set('cursor', cursor);
    const body = await okJSON<ProjectsPage>(
      await apiFetch(`/api/v1/projects?${params.toString()}`, { signal: opts.signal ?? null })
    );
    out.push(...toChoices(body).filter((p) => p.id !== opts.skip));
    cursor = body.nextCursor ?? '';
    if (!cursor) break;
  }
  return { projects: sortProjectChoices(out), truncated: cursor !== '' };
}

/** Orders choices global first, then by name. */
export function sortProjectChoices(projects: ProjectChoice[]): ProjectChoice[] {
  return [...projects].sort((a, b) => {
    const ga = a.slug === GLOBAL_PROJECT_SLUG;
    const gb = b.slug === GLOBAL_PROJECT_SLUG;
    if (ga !== gb) return ga ? -1 : 1;
    return a.name.localeCompare(b.name);
  });
}

/**
 * Whether the caller may publish artifacts in project: the list's
 * canCreate, which is the decision publish makes (pkg/artifacts canCreateIn).
 * A list the caller may not read (403, 404) answers false; other failures
 * throw. (A hub with artifacts disabled also answers 404.)
 */
export async function canPublishIn(projectId: string, signal?: AbortSignal): Promise<boolean> {
  const params = new URLSearchParams({ mine: '1', scope: projectId, limit: '1' });
  const res = await apiFetch(`/api/v1/artifacts?${params.toString()}`, {
    suppressAccessDeniedToast: true,
    signal: signal ?? null,
  });
  if (res.status === 403 || res.status === 404) return false;
  const body = await okJSON<ArtifactListResponse>(res);
  return body.canCreate === true;
}

/**
 * Checks projects in order, PUBLISH_CHECK_CONCURRENCY at a time, and
 * returns the publishable ones in the order given. onUpdate gets that list
 * so far (in order, only checked projects) each time a check passes, so a
 * caller can render it progressively. With firstOnly no new check starts
 * after the first pass, and the result holds that one project. Any failed
 * check fails the whole call, so a hub error never looks like "nowhere to
 * publish"; after a failure, or once signal aborts, no check starts and no
 * update is reported. signal also cancels the checks in flight.
 */
export async function filterPublishable(
  projects: ProjectChoice[],
  opts: {
    firstOnly?: boolean;
    check?: (id: string, signal?: AbortSignal) => Promise<boolean>;
    onUpdate?: (publishable: ProjectChoice[]) => void;
    signal?: AbortSignal;
  } = {}
): Promise<ProjectChoice[]> {
  const check = opts.check ?? canPublishIn;
  const signal = opts.signal;
  const allowed: boolean[] = projects.map(() => false);
  const passed = (): ProjectChoice[] => projects.filter((_, i) => allowed[i]);
  let next = 0;
  let stop = false;
  const halted = (): boolean => stop || signal?.aborted === true;
  const worker = async (): Promise<void> => {
    while (!halted() && next < projects.length) {
      const i = next++;
      let ok: boolean;
      try {
        ok = await check(projects[i].id, signal);
      } catch (err) {
        stop = true;
        throw err;
      }
      if (!ok || halted()) continue;
      allowed[i] = true;
      if (opts.firstOnly) stop = true;
      opts.onUpdate?.(passed());
    }
  };
  const workers = Math.min(PUBLISH_CHECK_CONCURRENCY, projects.length);
  await Promise.all(Array.from({ length: workers }, () => worker()));
  if (signal?.aborted) throw new DOMException('Aborted', 'AbortError');
  const out = passed();
  return opts.firstOnly ? out.slice(0, 1) : out;
}

/**
 * The project preselected for a new artifact: the global project when it
 * is publishable (canCreate: owner, member with publish rights, or a role
 * that grants artifact.create), or the only
 * choice when there is exactly one; otherwise none.
 */
export function defaultProjectChoice(publishable: ProjectChoice[]): string {
  const global = publishable.find((p) => p.slug === GLOBAL_PROJECT_SLUG);
  if (global) return global.id;
  return publishable.length === 1 ? publishable[0].id : '';
}

/**
 * Reports whether the caller can publish artifacts in at least one project
 * (checking `preferredProjectId` first when given, then the global project,
 * then remaining readable projects via `filterPublishable` with `firstOnly`).
 * Stops as soon as one publishable project is found.
 */
export async function canPublishAnywhere(
  opts: { preferredProjectId?: string | undefined; signal?: AbortSignal | undefined } = {}
): Promise<boolean> {
  const { preferredProjectId, signal } = opts;
  if (preferredProjectId) {
    if (await canPublishIn(preferredProjectId, signal)) return true;
  }
  const global = await findGlobalProject(signal);
  if (global && global.id !== preferredProjectId) {
    if (await canPublishIn(global.id, signal)) return true;
  }
  const { projects } = await listReadableProjects({ skip: global?.id, signal });
  const rest = preferredProjectId ? projects.filter((p) => p.id !== preferredProjectId) : projects;
  if (rest.length === 0) return false;
  const found = await filterPublishable(rest, {
    firstOnly: true,
    ...(signal ? { signal } : {}),
  });
  return found.length > 0;
}

/** One page of an artifact's ready versions, newest first. */
export async function listVersions(id: string, before = 0): Promise<VersionListResponse> {
  const query = before > 0 ? `?before=${before}` : '';
  return okJSON(await apiFetch(`${artifactPath(id)}/versions${query}`));
}

/** Mints a short-lived view of an HTML bundle version. */
export async function mintView(id: string, seq: number): Promise<ViewResponse> {
  return okJSON(await apiFetch(`${artifactPath(id)}/versions/${seq}/view`, { method: 'POST' }));
}

/**
 * A file to publish: its path in the bundle and either its bytes, or (for
 * a file kept unchanged from the current version) its size and digest.
 */
export type PublishFile =
  | { path: string; data: Blob }
  | { path: string; size: number; sha256: string };

export interface PublishRequest {
  /** Set to add a version to this artifact; unset to create an artifact. */
  artifactId?: string | undefined;
  /** Home project of a new artifact. */
  scope?: string | undefined;
  title?: string | undefined;
  key?: string | undefined;
  note?: string | undefined;
  /** Version kind; unset publishes. A review needs artifactId and base. */
  kind?: 'publish' | 'review' | undefined;
  /**
   * For a review, the version it was made against. The hub checks the
   * review against that version only and refuses it (409 stale_review)
   * unless it is still the current version.
   */
  base?: number | undefined;
  entry: string;
  files: PublishFile[];
  /** Called after each upload with the number of files uploaded so far. */
  onProgress?: ((done: number, total: number, path: string) => void) | undefined;
  /**
   * A version a failed attempt left pending. It is resumed when this
   * request publishes exactly the same thing; otherwise a new version is
   * created.
   */
  resume?: PendingPublish | null | undefined;
  /**
   * Publish even when someone is reviewing the current version. Without
   * it the hub may refuse the publish (ReviewOpenError).
   */
  force?: boolean | undefined;
  /**
   * For a review finalize, ask the hub to offer a wake confirmation (409
   * ReviewWakeOfferError) when the owning agent is user-suspended and the
   * caller may wake it.
   */
  offerWake?: boolean | undefined;
  /**
   * For a review finalize, ask the hub to wake a suspended owning agent
   * before delivering the review notice.
   */
  wake?: boolean | undefined;
  /**
   * Optional explicit grant-at-submit selections applied before mention
   * notifications are evaluated on review finalize (ptone/scion#5114).
   */
  grants?: FinalizeGrant[] | undefined;
  /**
   * For a review finalize, suppress mention notifications only ("Send without
   * notifying"). The artifact owner still receives the normal review summary.
   */
  suppressMentionNotifications?: boolean | undefined;
}

/** One explicit grant-at-submit selection sent on review finalize. */
export interface FinalizeGrant {
  kind: 'user' | 'agent';
  ref: string;
  permission: 'read' | 'review';
}

/** One typed principal target for POST /api/v1/artifacts/{id}/mentions/check. */
export interface MentionPrincipalRef {
  kind: 'user' | 'agent';
  ref: string;
}

/** One resolved recipient returned by POST /api/v1/artifacts/{id}/mentions/check. */
export interface MentionsCheckRecipient {
  handle?: string;
  kind: 'user' | 'agent';
  ref: string;
  displayName: string;
  accountStatus?: string;
  status: 'will_notify' | 'no_access';
  canRead: boolean;
  canGrant?: boolean;
  allowedGrantPermissions?: Array<'read' | 'review'>;
  defaultGrantPermission?: 'read' | 'review';
}

/** Response of POST /api/v1/artifacts/{id}/mentions/check. */
export interface MentionsCheckResponse {
  canGrant: boolean;
  recipients: MentionsCheckRecipient[];
  unresolved: string[];
  truncated: boolean;
}

/**
 * Checks read access and same-project grant-at-submit eligibility for
 * mentioned handles and/or typed principals before submitting a review.
 */
export async function checkArtifactMentions(
  id: string,
  req: { handles?: string[]; principals?: MentionPrincipalRef[] }
): Promise<MentionsCheckResponse> {
  const res = await apiFetch(`${artifactPath(id)}/mentions/check`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
  });
  return okJSON<MentionsCheckResponse>(res);
}

/** A pending version that a failed publish left behind. */
export interface PendingPublish {
  artifactId: string;
  seq: number;
  /** Files still to upload. */
  required: string[];
  /** Every file the hub asked for when the version was created. */
  all: string[];
  /** Identifies what was being published (manifest and metadata). */
  fingerprint: string;
}

/**
 * A publish that failed after its version was created. pending names that
 * version, so the next attempt with the same content resumes it instead
 * of leaving another pending version behind.
 */
export class PublishError extends Error {
  constructor(
    message: string,
    readonly pending: PendingPublish | null,
    /** The hub's error code, when it answered with one. */
    readonly code = ''
  ) {
    super(message);
    this.name = 'PublishError';
  }
}

/** One open review named in a review_open refusal. */
export interface ReviewOpenEntry {
  /** Display name, or "a reviewer"; never an id. */
  reviewer: string;
  /** Last activity, to the minute. */
  lastActivityAt: string;
  unsavedChanges: boolean;
}

/**
 * The hub refused a publish because reviews of the current version are
 * open (409 review_open). Nothing was created: publishing again with
 * force skips this check.
 */
export class ReviewOpenError extends PublishError {
  constructor(
    message: string,
    readonly reviews: ReviewOpenEntry[],
    readonly truncated: boolean,
    readonly base: number
  ) {
    super(message, null, 'review_open');
    this.name = 'ReviewOpenError';
  }
}

/** Reads a 409 review_open answer, or returns null for any other answer. */
async function reviewOpenError(res: Response): Promise<ReviewOpenError | null> {
  if (res.status !== 409) return null;
  let body: {
    error?: {
      code?: string;
      message?: string;
      details?: { reviews?: unknown; truncated?: unknown; base?: unknown };
    };
  } = {};
  try {
    body = (await res.clone().json()) as typeof body;
  } catch {
    return null;
  }
  if (body.error?.code !== 'review_open') return null;
  const details = body.error.details ?? {};
  const reviews = (Array.isArray(details.reviews) ? details.reviews : [])
    .filter((r): r is Record<string, unknown> => typeof r === 'object' && r !== null)
    .map((r) => ({
      reviewer: typeof r.reviewer === 'string' && r.reviewer ? r.reviewer : 'a reviewer',
      lastActivityAt: typeof r.lastActivityAt === 'string' ? r.lastActivityAt : '',
      unsavedChanges: r.unsavedChanges === true,
    }));
  return new ReviewOpenError(
    body.error.message || 'Someone is reviewing this version.',
    reviews,
    details.truncated === true,
    typeof details.base === 'number' ? details.base : 0
  );
}

/**
 * The hub paused a review finalize because the owning agent is user-suspended
 * and the caller may wake it (409 agent_not_running with canWake=true).
 * The pending version stays intact in `pending` so the caller can retry
 * finalize with `wake: true` (confirmed) or `offerWake: false` (declined).
 */
export class ReviewWakeOfferError extends PublishError {
  constructor(
    message: string,
    readonly offer: WakeOffer,
    pending: PendingPublish | null
  ) {
    super(message, pending, 'agent_not_running');
    this.name = 'ReviewWakeOfferError';
  }
}

/** How long the hub keeps a version that was never finalized. */
export const PENDING_VERSION_LIFETIME = '24 hours';

/**
 * Publishes files as a new artifact or a new version of one, through the
 * two-step API: create the pending version with the manifest, upload the
 * files the hub asks for, then finalize.
 */
export async function publishFiles(req: PublishRequest): Promise<ArtifactResponse> {
  const manifest: ManifestFile[] = [];
  const byPath = new Map<string, Blob>();
  for (const f of req.files) {
    if ('data' in f) {
      manifest.push({ path: f.path, size: f.data.size, sha256: await sha256Hex(f.data) });
      byPath.set(f.path, f.data);
    } else {
      manifest.push({ path: f.path, size: f.size, sha256: f.sha256 });
    }
  }
  const body: CreateVersionRequest = { entry: req.entry, files: manifest };
  if (req.title) body.title = req.title;
  if (req.key) body.key = req.key;
  if (req.note) body.note = req.note;
  if (req.kind === 'review') body.kind = 'review';
  if (!req.artifactId && req.scope) body.scope = req.scope;
  // force decides only whether the create may go ahead; it is not part of
  // what is published, so a resumed version matches either way.
  const fingerprint = JSON.stringify([req.artifactId ?? '', body]);
  if (req.force) body.force = true;

  let pending: PendingPublish;
  let createWarnings: string[] = [];
  if (req.resume && req.resume.fingerprint === fingerprint) {
    pending = req.resume;
  } else {
    const createPath = req.artifactId
      ? `${artifactPath(req.artifactId)}/versions`
      : '/api/v1/artifacts';
    const createRes = await apiFetch(createPath, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    });
    const refused = await reviewOpenError(createRes);
    if (refused) throw refused;
    const created = await okJSON<PendingVersionResponse>(createRes);
    createWarnings = created.warnings ?? [];
    const asked = created.upload.required ?? [];
    pending = {
      artifactId: created.artifact.id,
      seq: created.version.seq,
      required: asked,
      all: asked,
      fingerprint,
    };
  }
  const { artifactId: id, seq, required } = pending;
  // Files still to upload. Each successful upload is taken off, so a
  // failure reports, and the next attempt uploads, only what is left.
  let remaining = [...required];
  const left = (): PendingPublish => ({ ...pending, required: remaining });
  const fail = async (res: Response, prefix: string): Promise<never> => {
    let body: {
      error?: { code?: string; details?: { missing?: unknown; missingCount?: unknown } };
    } = {};
    try {
      body = (await res.clone().json()) as typeof body;
    } catch {
      // Not JSON; the status decides.
    }
    const code = body.error?.code ?? '';
    // A review the hub refused is discarded: say why in this page's terms.
    if (code === 'unmarked_changes') {
      throw new PublishError(reviewRejectedMessage(body), null, code);
    }
    if (code === 'stale_review') {
      throw new PublishError(
        'Your review was not saved: a newer version was published, or is being published. The review now starts from the current version; your discarded text is kept read-only to copy from.',
        null,
        code
      );
    }
    if (res.status === 409) {
      const offer = wakeOfferFromErrorBody(body);
      if (offer) {
        const msg =
          (body as { error?: { message?: string } }).error?.message || 'Agent is suspended';
        throw new ReviewWakeOfferError(msg, offer, left());
      }
    }
    const message = prefix + (await extractApiError(res, `HTTP ${res.status}`));
    // The version is gone (404), no longer pending (409 conflict), or not
    // the caller's (403): another attempt must start a new version.
    const gone =
      res.status === 404 || res.status === 403 || (res.status === 409 && code === 'conflict');
    if (gone) throw new PublishError(message, null, code);
    // Finalize found files missing: upload those next time. The hub lists
    // at most a few; when it lists fewer than are missing, upload them all.
    const missing = body.error?.details?.missing;
    if (code === 'incomplete') {
      const all =
        Array.isArray(missing) && missing.length === body.error?.details?.missingCount
          ? (missing as unknown[]).filter((p): p is string => typeof p === 'string')
          : pending.all;
      remaining = all.filter((p) => byPath.has(p));
    }
    throw new PublishError(message, left(), code);
  };
  let done = 0;
  for (const path of required) {
    const data = byPath.get(path);
    if (!data) {
      throw new PublishError(`The hub asked for ${path}, which is not being uploaded.`, null);
    }
    const m = manifest.find((x) => x.path === path)!;
    let res: Response;
    try {
      res = await apiFetch(`${artifactPath(id)}/versions/${seq}/files/${encodePath(path)}`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/octet-stream', 'X-Content-SHA256': m.sha256 },
        body: data,
      });
    } catch (err) {
      throw new PublishError(
        `${path}: ${err instanceof Error ? err.message : 'upload failed'}`,
        left()
      );
    }
    if (!res.ok) await fail(res, `${path}: `);
    remaining = remaining.filter((p) => p !== path);
    done++;
    req.onProgress?.(done, required.length, path);
  }
  let res: Response;
  try {
    const finalizeBody: {
      base?: number | undefined;
      offer_wake?: boolean;
      wake?: boolean;
      grants?: FinalizeGrant[];
      suppress_mention_notifications?: boolean;
    } = {
      base: req.base,
    };
    if (req.offerWake) finalizeBody.offer_wake = true;
    if (req.wake) finalizeBody.wake = true;
    if (req.grants && req.grants.length > 0) finalizeBody.grants = req.grants;
    if (req.suppressMentionNotifications) finalizeBody.suppress_mention_notifications = true;
    res = await apiFetch(
      `${artifactPath(id)}/versions/${seq}/finalize`,
      req.kind === 'review'
        ? {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify(finalizeBody),
          }
        : { method: 'POST' }
    );
  } catch (err) {
    throw new PublishError(err instanceof Error ? err.message : 'finalize failed', left());
  }
  if (!res.ok) await fail(res, '');
  const finalized = (await res.json()) as ArtifactResponse;
  // The create's warnings (a publish forced over open reviews) come first.
  if (createWarnings.length > 0) {
    finalized.warnings = [...createWarnings, ...(finalized.warnings ?? [])];
  }
  return finalized;
}

/** The answer to a review heartbeat. */
export interface ReviewBeatResponse {
  /** The artifact's current version. */
  currentSeq: number;
}

/** What a review heartbeat reports. */
export interface ReviewBeat {
  /** The version under review. */
  base: number;
  /** The review text changed since the last beat. */
  edited: boolean;
  /** The review text differs from the text the review started from. */
  dirty: boolean;
}

/**
 * A new review session id: 128 random bits, base64url, 22 characters of
 * [A-Za-z0-9_-] (the hub accepts 22 to 64 such characters).
 */
export function newReviewSessionId(): string {
  const bytes = new Uint8Array(16);
  crypto.getRandomValues(bytes);
  let bin = '';
  for (const b of bytes) bin += String.fromCharCode(b);
  return btoa(bin).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
}

function reviewSessionPath(artifactId: string, sessionId: string): string {
  return `${artifactPath(artifactId)}/review-sessions/${encodeURIComponent(sessionId)}`;
}

/** Sends one heartbeat of the caller's open review of an artifact. */
export async function putReviewSession(
  artifactId: string,
  sessionId: string,
  beat: ReviewBeat
): Promise<ReviewBeatResponse> {
  return okJSON<ReviewBeatResponse>(
    await apiFetch(reviewSessionPath(artifactId, sessionId), {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(beat),
    })
  );
}

/**
 * Tells the hub the caller's review ended: the review was closed (Save,
 * Cancel) or its page left. With keepalive the request outlives the page,
 * for pagehide. Failures are ignored: the hub stops counting a session at
 * most five minutes after its last beat anyway.
 */
export async function endReviewSession(
  artifactId: string,
  sessionId: string,
  opts: { keepalive?: boolean } = {}
): Promise<void> {
  try {
    await apiFetch(reviewSessionPath(artifactId, sessionId), {
      method: 'DELETE',
      keepalive: opts.keepalive === true,
    });
  } catch {
    // Best effort.
  }
}

// ---------------------------------------------------------------------------
// Durable artifact review drafts (ptone/scion#7116, ptone/scion#8471)
// ---------------------------------------------------------------------------

/** Maximum UTF-8 byte length of a saved draft body or carried body (1 MiB). */
export const MAX_DRAFT_BODY_BYTES = 1 << 20;

/** Maximum serialized request size sent with fetch keepalive on tab hide (60 KiB). */
export const DRAFT_KEEPALIVE_LIMIT_BYTES = 60 * 1024;

/** Read-only earlier review text kept when a draft was moved to a newer version. */
export interface CarriedReviewDraft {
  base: number;
  body: string;
}

/** The caller's saved draft review of an artifact. */
export interface ReviewDraft {
  rev: number;
  base: number;
  entry: string;
  body: string;
  note: string;
  carried: CarriedReviewDraft | null;
  savedAt: string;
  createdAt: string;
}

/** Body of GET /api/v1/artifacts/{id}/review-draft. */
export interface ReviewDraftResponse {
  draft: ReviewDraft | null;
  currentSeq: number;
}

/** Body of PUT /api/v1/artifacts/{id}/review-draft. */
export interface PutReviewDraftRequest {
  rev: number;
  base: number;
  entry: string;
  body: string;
  note: string;
  carried?: CarriedReviewDraft | null;
  clientSavedAt?: string;
}

/** Body of 200 response from PUT /api/v1/artifacts/{id}/review-draft. */
export interface PutReviewDraftResponse {
  rev: number;
  savedAt: string;
  currentSeq: number;
}

/**
 * Thrown when PUT or conditional DELETE /review-draft fails with 409
 * draft_conflict because another device or tab wrote a newer revision.
 * The server never returns the draft body in a 409; the client calls
 * getReviewDraft if the user chooses to load it.
 */
export class DraftConflictError extends Error {
  readonly status = 409;
  readonly code = 'draft_conflict';
  readonly rev: number;
  readonly savedAt: string | null;
  readonly base: number;

  constructor(message: string, rev: number, savedAt: string | null, base: number) {
    super(message);
    this.name = 'DraftConflictError';
    this.rev = rev;
    this.savedAt = savedAt;
    this.base = base;
  }
}

/** Structured error for non-conflict review-draft API failures. */
export class DraftApiError extends Error {
  readonly status: number;
  readonly code: string;
  readonly limit: number | undefined;
  readonly retryAfterMs: number | undefined;

  constructor(
    message: string,
    status: number,
    code: string,
    opts?: { limit?: number | undefined; retryAfterMs?: number | undefined }
  ) {
    super(message);
    this.name = 'DraftApiError';
    this.status = status;
    this.code = code;
    this.limit = opts?.limit;
    this.retryAfterMs = opts?.retryAfterMs;
  }
}

function reviewDraftPath(artifactId: string, rev?: number): string {
  const base = `${artifactPath(artifactId)}/review-draft`;
  return typeof rev === 'number' && rev > 0
    ? `${base}?rev=${encodeURIComponent(String(rev))}`
    : base;
}

/** Parses an HTTP Retry-After header (seconds or HTTP-date) into milliseconds. */
export function parseRetryAfterMs(header: string | null, nowMs = Date.now()): number | undefined {
  if (!header) return undefined;
  const trimmed = header.trim();
  if (!trimmed) return undefined;
  if (/^\d+$/.test(trimmed)) {
    return Number(trimmed) * 1000;
  }
  const ts = Date.parse(trimmed);
  if (Number.isFinite(ts)) {
    return Math.max(0, ts - nowMs);
  }
  return undefined;
}

async function throwDraftError(res: Response): Promise<never> {
  let body: {
    error?: {
      code?: string;
      message?: string;
      details?: {
        rev?: unknown;
        savedAt?: unknown;
        base?: unknown;
        limit?: unknown;
      };
    };
  } = {};
  try {
    body = (await res.clone().json()) as typeof body;
  } catch {
    // Not JSON; fall through with status.
  }
  const code = body.error?.code ?? '';
  const details = body.error?.details ?? {};
  if (res.status === 409 && code === 'draft_conflict') {
    throw new DraftConflictError(
      body.error?.message || 'This draft review was changed elsewhere.',
      typeof details.rev === 'number' ? details.rev : 0,
      typeof details.savedAt === 'string' && details.savedAt ? details.savedAt : null,
      typeof details.base === 'number' ? details.base : 0
    );
  }
  const message = body.error?.message || (await extractApiError(res, `HTTP ${res.status}`));
  const limit = typeof details.limit === 'number' ? details.limit : undefined;
  const retryAfterMs = parseRetryAfterMs(res.headers.get('Retry-After'));
  throw new DraftApiError(message, res.status, code, { limit, retryAfterMs });
}

/** Reads the caller's saved review draft for an artifact (null when none exists). */
export async function getReviewDraft(
  artifactId: string,
  opts: { signal?: AbortSignal } = {}
): Promise<ReviewDraftResponse> {
  const res = await apiFetch(reviewDraftPath(artifactId), {
    method: 'GET',
    ...(opts.signal ? { signal: opts.signal } : {}),
  });
  if (!res.ok) await throwDraftError(res);
  return (await res.json()) as ReviewDraftResponse;
}

/** Creates (rev=0) or updates (rev=N) the caller's saved review draft. */
export async function putReviewDraft(
  artifactId: string,
  req: PutReviewDraftRequest,
  opts: { keepalive?: boolean; signal?: AbortSignal } = {}
): Promise<PutReviewDraftResponse> {
  const res = await apiFetch(reviewDraftPath(artifactId), {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(req),
    keepalive: opts.keepalive === true,
    ...(opts.signal && !opts.keepalive ? { signal: opts.signal } : {}),
  });
  if (!res.ok) await throwDraftError(res);
  return (await res.json()) as PutReviewDraftResponse;
}

/** Deletes the caller's saved review draft, optionally conditional on rev. */
export async function deleteReviewDraft(
  artifactId: string,
  opts: { rev?: number; signal?: AbortSignal } = {}
): Promise<void> {
  const res = await apiFetch(reviewDraftPath(artifactId, opts.rev), {
    method: 'DELETE',
    ...(opts.signal ? { signal: opts.signal } : {}),
  });
  if (res.status === 204 || res.ok) return;
  await throwDraftError(res);
}

/**
 * Derives a safe local download filename from an untrusted hub entry_path
 * (security condition C6): uses only the final path element (splitting on
 * both '/' and '\\'), refuses empty/'.'/'..'/volume/control-char names, and
 * falls back to `review-of-v<base>.md`.
 */
export function safeReviewDownloadName(entryPath: string, base: number): string {
  const fallback = `review-of-v${base}.md`;
  if (!entryPath) return fallback;
  // Reject control characters anywhere in the path, absolute/volume/UNC paths,
  // or trailing separators.
  // eslint-disable-next-line no-control-regex
  if (/[\u0000-\u001f\u007f]/.test(entryPath)) return fallback;
  if (
    entryPath.startsWith('/') ||
    entryPath.startsWith('\\') ||
    /^[A-Za-z]:/.test(entryPath) ||
    entryPath.endsWith('/') ||
    entryPath.endsWith('\\')
  ) {
    return fallback;
  }
  const parts = entryPath.split(/[/\\]/);
  const last = parts[parts.length - 1] ?? '';
  if (!last || last === '.' || last === '..' || last.includes(':') || /^[A-Za-z]:/.test(last)) {
    return fallback;
  }
  const stem = last.replace(/\.md$/i, '');
  if (!stem || stem === '.' || stem === '..') {
    return fallback;
  }
  return `${stem}-review-of-v${base}.md`;
}

/** Triggers a browser download of plain text without touching browser storage. */
export function downloadTextFile(filename: string, text: string): void {
  const blob = new Blob([text], { type: 'text/markdown;charset=utf-8' });
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = filename;
  a.style.display = 'none';
  document.body.appendChild(a);
  try {
    a.click();
  } finally {
    a.remove();
    setTimeout(() => URL.revokeObjectURL(url), 100);
  }
}

/** A file of a review the hub refused (code unmarked_changes). */
interface UnmarkedFile {
  path?: string;
  change?: string;
  hunks?: { line?: number }[];
}

/** Explains an unmarked_changes refusal: where the review changed text. */
export function reviewRejectedMessage(body: { error?: { details?: unknown } }): string {
  const details = (body.error?.details ?? {}) as { files?: unknown };
  const files = Array.isArray(details.files) ? (details.files as UnmarkedFile[]) : [];
  const where = files
    .slice(0, 3)
    .map((f) => {
      const lines = (f.hunks ?? [])
        .map((h) => h.line)
        .filter((n): n is number => typeof n === 'number');
      if (f.change === 'modified' && lines.length > 0) {
        return `${f.path ?? ''} (line ${lines.slice(0, 5).join(', ')})`;
      }
      return `${f.path ?? ''} (${f.change ?? 'changed'})`;
    })
    .join('; ');
  return (
    'Your review changes text outside marks' +
    (where ? `: ${where}` : '') +
    '. A review may only add marks: mark every change with the toolbar. The review was not saved.'
  );
}

/** The message to show for a failed publish. */
export function publishErrorMessage(err: unknown): string {
  const message = (err instanceof Error ? err.message : 'Publishing failed').replace(/\.+$/, '');
  if (err instanceof PublishError && err.pending) {
    return `${message}. Publish again to retry; the upload continues where it stopped. If you do not, the unfinished version is removed after ${PENDING_VERSION_LIFETIME}.`;
  }
  return message;
}

/** One row of GET /api/v1/artifacts?mine=1 (pkg/artifacts/list.go). */
export interface ArtifactListItem extends Artifact {
  /** The current version is a review awaiting the owner. */
  reviewOnLatest: boolean;
  /** The caller has an open review request on this artifact (when gate is on). */
  reviewRequested?: boolean;
  /** The caller has a saved review draft on this artifact (when drafts gate is on). */
  reviewInDraft?: boolean;
  /** Why the caller sees the artifact. */
  access?: ArtifactAccess;
  /** In a list narrowed to a project: homed elsewhere and shared with it. */
  sharedWithScope?: boolean;
  /** The artifact's home project was deleted. */
  scopeDeleted?: boolean;
  /** Set on rows with scopeDeleted: the caller may move the artifact. */
  canManage?: boolean;
}

/** Why the caller sees an artifact in the list. */
export type ArtifactAccess = 'owned' | 'project' | 'shared';

/** Body of GET /api/v1/artifacts?mine=1. */
export interface ArtifactListResponse {
  artifacts: ArtifactListItem[];
  /** Opaque cursor of the next page; absent on the last page. */
  nextCursor?: string;
  /**
   * On a list narrowed to a project (scope=): the caller may publish
   * artifacts there. Absent otherwise.
   */
  canCreate?: boolean;
}

/** Filters of the artifact list. */
export interface ArtifactListFilters {
  /** Unified filter query (`?q=`). */
  q?: string;
  /** Only artifacts the caller owns (used by chat artifact picker). */
  ownedOnly?: boolean;
  /**
   * Only artifacts homed in this project, plus those shared with it when
   * the caller may read there (the list endpoint's scope filter).
   */
  scope?: string;
}

/**
 * URL of one page of the caller's artifact list. Empty filters are left
 * out, so a cursor (bound by the hub to the exact filters) stays valid.
 */
export function artifactListUrl(
  filters: ArtifactListFilters,
  cursor?: string,
  limit?: number
): string {
  const params = new URLSearchParams({ mine: '1' });
  const q = filters.q?.trim();
  if (q) params.set('q', q);
  if (filters.ownedOnly) params.set('owner', 'me');
  if (filters.scope) params.set('scope', filters.scope);
  if (cursor) params.set('cursor', cursor);
  if (limit) params.set('limit', String(limit));
  return `/api/v1/artifacts?${params.toString()}`;
}

/**
 * Path of an artifact's page in the web UI; seq above 0 names one of its
 * versions, 0 the current one.
 */
export function artifactPagePath(
  a: Pick<Artifact, 'id' | 'scopeRef'>,
  seq = 0,
  origin: ArtifactOrigin = 'project'
): string {
  const base = `/projects/${encodeURIComponent(a.scopeRef)}/artifacts/${encodeURIComponent(a.id)}`;
  const path = seq > 0 ? `${base}/v/${seq}` : base;
  return origin === 'artifacts' ? `${path}?${ARTIFACT_ORIGIN_PARAM}=artifacts` : path;
}

/**
 * Where an artifact's page was opened from (ptone/scion#6847): the
 * hub-wide Artifacts list, or (by default) the artifact's project. Its
 * page goes back there, after a delete too.
 */
export type ArtifactOrigin = 'artifacts' | 'project';

/**
 * The query parameter that records an Artifacts-list origin on the page's
 * URL, so a reload or a link opened in a new tab keeps it.
 */
export const ARTIFACT_ORIGIN_PARAM = 'from';

/** The origin an artifact page path records; a path without one is the project's. */
export function artifactOriginOf(path: string): ArtifactOrigin {
  const q = path.indexOf('?');
  if (q < 0) return 'project';
  const query = path.slice(q + 1).split('#')[0];
  return new URLSearchParams(query).get(ARTIFACT_ORIGIN_PARAM) === 'artifacts'
    ? 'artifacts'
    : 'project';
}

// ---------------------------------------------------------------------------
// Sharing: share links, grants, expiry and moving (pkg/artifacts/links.go,
// pkg/artifacts/grants.go)
// ---------------------------------------------------------------------------

/** A share link. Tokens are never included in list responses; use revealLink when retrievable. */
export interface ShareLink {
  id: string;
  createdAt: string;
  expiresAt: string;
  /** "user:<id>" of the user who created it. */
  createdBy?: string;
  /** True when the hub holds an encrypted token for this link and can reveal it. */
  retrievable?: boolean;
  /** Advisory flag: caller satisfies the link-secret policy to reveal this link. */
  canReveal?: boolean;
  /** Advisory flag: caller satisfies the link-secret policy to extend this link. */
  canExtend?: boolean;
}

/** POST /api/v1/artifacts/{id}/links/{linkId}/reveal. */
export interface RevealLinkResponse {
  link: ShareLink;
  /** Hub-relative path of the link. */
  url: string;
  /** Absolute link on the hub's content host, when configured. */
  shareUrl?: string;
}

/** POST /api/v1/artifacts/{id}/links/{linkId}/extend. */
export interface ExtendLinkResponse {
  link: ShareLink;
  previousExpiresAt: string;
  clampedToArtifactExpiry?: boolean;
}

/** POST /api/v1/artifacts/{id}/links. */
export interface CreateLinkResponse {
  link: ShareLink;
  /** Hub-relative path of the link; shown once, never retrievable later. */
  url: string;
  /**
   * The absolute link on the hub's content host
   * (server.hub.content_url), present only when the hub has one; built by the
   * hub from its configuration, never from the request.
   */
  shareUrl?: string;
  /** The link ends earlier than asked because the artifact expires then. */
  clampedToArtifactExpiry?: boolean;
}

/**
 * Grant permissions. The levels form a ladder, read, review, write, admin:
 * each includes the ones before it. Review (a user only) lets someone read
 * the artifact and publish reviews of it (ptone/scion#4538,
 * ptone/scion#5145).
 */
export type GrantPermission = 'read' | 'review' | 'write' | 'admin';

/** CreatedBy marker for a role-gated bounded review grant (agent review request, ptone/scion#5548). */
export const BOUNDED_REVIEW_CREATOR = 'system:review_request';

/** CreatedBy marker for an automatic role-gated sponsor review grant (ptone/scion#7134). */
export const SPONSOR_REVIEW_CREATOR = 'system:sponsor_review';

/**
 * Whether a grant's createdBy marker denotes a role-gated review grant that
 * counts only while the subject holds a read role in the home project
 * (mirrors pkg/artifacts/read.go isRoleGatedCreator).
 */
export function isRoleGatedCreator(createdBy?: string): boolean {
  return createdBy === BOUNDED_REVIEW_CREATOR || createdBy === SPONSOR_REVIEW_CREATOR;
}

/** A grant to a user or agent ("principal") or a project ("scope"). */
export interface ArtifactGrant {
  id: string;
  subjectKind: 'principal' | 'scope';
  /** "user:<id>" or "agent:<id>" for a principal, a project id for a scope. */
  subjectRef: string;
  permission: GrantPermission;
  /** The home project's grant: listed first, never removed. */
  home?: boolean;
  createdAt: string;
  createdBy?: string;
}

/** GET /api/v1/artifacts/{id}/grants. */
export interface GrantListResponse {
  grants: ArtifactGrant[];
  /** Grants to other projects, and moves to them, are turned on. */
  crossProjectSharing: boolean;
}

/** PATCH /api/v1/artifacts/{id}. */
export interface PatchArtifactResponse {
  artifact: Artifact;
  linksCutShort?: number;
  grantsRemoved?: number;
}

/** A share link lifetime the Share dialog offers. */
export interface LinkLifetime {
  label: string;
  hours: number;
}

/**
 * The preset share link lifetimes. The Share dialog offers those up to the
 * hub's maximum (see linkLifetimeChoices).
 */
export const LINK_LIFETIMES: ReadonlyArray<LinkLifetime> = [
  { label: '1 day', hours: 24 },
  { label: '7 days', hours: 7 * 24 },
  { label: '30 days', hours: 30 * 24 },
];

/** The share link lifetime preselected when the hub does not say, in hours. */
export const DEFAULT_LINK_HOURS = 7 * 24;

/** A label for a link lifetime: whole days in days, otherwise hours. */
export function linkLifetimeLabel(hours: number): string {
  if (hours % 24 === 0) return hours === 24 ? '1 day' : `${hours / 24} days`;
  return hours === 1 ? '1 hour' : `${hours} hours`;
}

/**
 * The share link lifetimes to offer, shortest first, and the one to
 * preselect, from the hub's default and maximum on GET /links
 * (ptone/scion#4585): the presets up to the maximum, plus the default and
 * the maximum when they are not presets. The hub refuses a longer lifetime,
 * and applies its default when none is given. Without both values (an older
 * hub) it is the presets with DEFAULT_LINK_HOURS.
 */
export function linkLifetimeChoices(
  defaultHours?: number,
  maxHours?: number
): { options: LinkLifetime[]; selected: number } {
  const valid = (h?: number): h is number => typeof h === 'number' && Number.isInteger(h) && h > 0;
  if (!valid(defaultHours) || !valid(maxHours)) {
    return { options: [...LINK_LIFETIMES], selected: DEFAULT_LINK_HOURS };
  }
  const selected = Math.min(defaultHours, maxHours);
  const hours = new Set(LINK_LIFETIMES.map((l) => l.hours).filter((h) => h <= maxHours));
  hours.add(selected);
  hours.add(maxHours);
  const sorted = [...hours].sort((a, b) => a - b);
  return { options: sorted.map((h) => ({ label: linkLifetimeLabel(h), hours: h })), selected };
}

/** Labels of the grant permissions. */
export const PERMISSION_LABELS: Record<GrantPermission, string> = {
  read: 'Can view',
  review: 'Can review',
  write: 'Can edit',
  admin: 'Can manage',
};

/**
 * The permissions the Share dialog's permission menus offer, weakest first.
 * Review is given from a steward's add row, and a review grant is shown
 * with its label only.
 */
export const SELECTABLE_PERMISSIONS: readonly GrantPermission[] = ['read', 'write', 'admin'];

/** Body of GET /api/v1/artifacts/{id}/links. */
export interface ShareLinkList {
  links: ShareLink[];
  /** Lifetime, in hours, of a link created without one; absent from older hubs. */
  defaultTtlHours?: number;
  /** Longest lifetime, in hours, the hub accepts; absent from older hubs. */
  maxTtlHours?: number;
  /** Maximum extension lifetime from now, in hours (min(maxTtlHours, 720)). */
  maxExtendTtlHours?: number;
}

/** Lists an artifact's unexpired share links, with the hub's link lifetimes. */
export async function listLinks(id: string): Promise<ShareLinkList> {
  const body = await okJSON<ShareLinkList>(await apiFetch(`${artifactPath(id)}/links`));
  return { ...body, links: body.links ?? [] };
}

/** Creates a share link that lasts ttlHours. */
export async function createLink(id: string, ttlHours: number): Promise<CreateLinkResponse> {
  return okJSON(
    await apiFetch(`${artifactPath(id)}/links`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ ttlHours }),
    })
  );
}

/** Revokes a share link. */
export async function revokeLink(id: string, linkId: string): Promise<void> {
  const res = await apiFetch(`${artifactPath(id)}/links/${encodeURIComponent(linkId)}`, {
    method: 'DELETE',
  });
  if (!res.ok) throw new Error(await extractApiError(res, `HTTP ${res.status}`));
}

/** Explicitly reveals and decrypts the capability URL of an active retrievable share link. */
export async function revealLink(id: string, linkId: string): Promise<RevealLinkResponse> {
  return okJSON(
    await apiFetch(`${artifactPath(id)}/links/${encodeURIComponent(linkId)}/reveal`, {
      method: 'POST',
    })
  );
}

/** Extends an active share link's expiry to ttlHours from now (clamped server-side). */
export async function extendLink(
  id: string,
  linkId: string,
  ttlHours: number
): Promise<ExtendLinkResponse> {
  return okJSON(
    await apiFetch(`${artifactPath(id)}/links/${encodeURIComponent(linkId)}/extend`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ ttlHours }),
    })
  );
}

/**
 * Deletes an artifact (DELETE /api/v1/artifacts/{id}, ptone/scion#4529). The
 * hub answers 204; a 403 (the caller may read but not delete it) or a 404
 * (gone, or moved meanwhile) throws with the hub's message.
 */
export async function deleteArtifact(id: string): Promise<void> {
  const res = await apiFetch(artifactPath(id), { method: 'DELETE' });
  if (!res.ok) {
    throw new ArtifactDeleteError(await extractApiError(res, `HTTP ${res.status}`), res.status);
  }
}

/** A refused or failed delete, with the hub's HTTP status. */
export class ArtifactDeleteError extends Error {
  constructor(
    message: string,
    readonly status: number
  ) {
    super(message);
    this.name = 'ArtifactDeleteError';
  }
}

/** One eligible target agent from GET /api/v1/artifacts/{id}/transfer-targets. */
export interface TransferCandidate {
  id: string;
  slug: string;
  name: string;
  phase: string;
}

/** GET /api/v1/artifacts/{id}/transfer-targets. */
export interface TransferTargetsResponse {
  agents: TransferCandidate[];
  truncated: boolean;
}

/** POST /api/v1/artifacts/{id}/transfer request body. */
export interface TransferArtifactRequest {
  to: string;
  expectOwner: string;
  clearKey?: boolean;
}

/** Best-effort notification outcomes from POST /api/v1/artifacts/{id}/transfer. */
export interface TransferNoticeResult {
  newOwner: boolean;
  formerOwner: boolean;
}

/** POST /api/v1/artifacts/{id}/transfer response body. */
export interface TransferArtifactResponse {
  artifact: ArtifactResponse;
  notified: TransferNoticeResult;
}

/** A refused or failed ownership transfer or target listing, with HTTP status and hub code. */
export class ArtifactTransferError extends Error {
  constructor(
    message: string,
    readonly status: number,
    readonly code: string
  ) {
    super(message);
    this.name = 'ArtifactTransferError';
  }
}

async function throwTransferError(res: Response): Promise<never> {
  let code = '';
  let message = '';
  try {
    const body = (await res.clone().json()) as {
      error?: { code?: string; message?: string };
    };
    if (typeof body.error?.code === 'string') code = body.error.code;
    if (typeof body.error?.message === 'string') message = body.error.message;
  } catch {
    // Fall back to extractApiError below.
  }
  if (!message) {
    message = await extractApiError(res, `HTTP ${res.status}`);
  }
  throw new ArtifactTransferError(message, res.status, code);
}

/** Lists agents eligible to take ownership of an artifact. */
export async function listTransferTargets(
  id: string,
  signal?: AbortSignal
): Promise<TransferTargetsResponse> {
  const res = await apiFetch(`${artifactPath(id)}/transfer-targets`, {
    signal: signal ?? null,
  });
  if (!res.ok) await throwTransferError(res);
  const body = (await res.json()) as TransferTargetsResponse;
  return {
    agents: body.agents ?? [],
    truncated: body.truncated === true,
  };
}

/** Transfers ownership of an agent-owned artifact to another agent. */
export async function transferArtifact(
  id: string,
  req: TransferArtifactRequest
): Promise<TransferArtifactResponse> {
  const body: TransferArtifactRequest = {
    to: req.to,
    expectOwner: req.expectOwner,
  };
  if (req.clearKey) body.clearKey = true;
  const res = await apiFetch(`${artifactPath(id)}/transfer`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  if (!res.ok) await throwTransferError(res);
  return (await res.json()) as TransferArtifactResponse;
}

/** Lists an artifact's grants, the home project's first. */
export async function listGrants(id: string): Promise<GrantListResponse> {
  const body = await okJSON<GrantListResponse>(await apiFetch(`${artifactPath(id)}/grants`));
  return { grants: body.grants ?? [], crossProjectSharing: !!body.crossProjectSharing };
}

/** Adds a grant, or changes the permission of the subject's grant. */
export async function putGrant(
  id: string,
  subjectKind: ArtifactGrant['subjectKind'],
  subjectRef: string,
  permission: GrantPermission
): Promise<ArtifactGrant> {
  const body = await okJSON<{ grant: ArtifactGrant }>(
    await apiFetch(`${artifactPath(id)}/grants`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ subjectKind, subjectRef, permission }),
    })
  );
  return body.grant;
}

/** Removes a grant. */
export async function deleteGrant(id: string, grantId: string): Promise<void> {
  const res = await apiFetch(`${artifactPath(id)}/grants/${encodeURIComponent(grantId)}`, {
    method: 'DELETE',
  });
  if (!res.ok) throw new Error(await extractApiError(res, `HTTP ${res.status}`));
}

/** Lists review requests on an artifact (GET /api/v1/artifacts/{id}/review-requests). */
export async function listReviewRequests(id: string): Promise<ListReviewRequestsResponse> {
  const res = await okJSON<ListReviewRequestsResponse>(
    await apiFetch(`${artifactPath(id)}/review-requests`)
  );
  return { requests: res.requests ?? [] };
}

/** A failed review-request withdraw, carrying HTTP status and hub error code. */
export class WithdrawReviewRequestError extends Error {
  constructor(
    message: string,
    readonly status: number,
    readonly code: string
  ) {
    super(message);
    this.name = 'WithdrawReviewRequestError';
  }
}

/** Withdraws an open review request on an artifact (POST /api/v1/artifacts/{id}/review-requests/{rid}/withdraw). */
export async function withdrawReviewRequest(
  id: string,
  requestId: string
): Promise<WithdrawReviewRequestResponse> {
  const res = await apiFetch(
    `${artifactPath(id)}/review-requests/${encodeURIComponent(requestId)}/withdraw`,
    { method: 'POST' }
  );
  if (!res.ok) {
    let code = '';
    try {
      const body = (await res.clone().json()) as {
        code?: string;
        error?: { code?: string };
      };
      if (typeof body?.error?.code === 'string') code = body.error.code;
      else if (typeof body?.code === 'string') code = body.code;
    } catch {
      // non-JSON error body
    }
    throw new WithdrawReviewRequestError(
      await extractApiError(res, `HTTP ${res.status}`),
      res.status,
      code
    );
  }
  return (await res.json()) as WithdrawReviewRequestResponse;
}

/** Requests review of an artifact from one or more user principals (ptone/scion#9306). */
export async function createReviewRequests(
  id: string,
  body: CreateReviewRequestsBody
): Promise<CreateReviewRequestsResponse> {
  const payload: CreateReviewRequestsBody = { reviewers: body.reviewers };
  if (body.note !== undefined && body.note !== '') {
    payload.note = body.note;
  }
  const res = await okJSON<CreateReviewRequestsResponse>(
    await apiFetch(`${artifactPath(id)}/review-requests`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    })
  );
  return { requests: res.requests ?? [] };
}

/** A failed review-request dismiss, carrying HTTP status and hub error code. */
export class DismissReviewRequestError extends Error {
  constructor(
    message: string,
    readonly status: number,
    readonly code: string
  ) {
    super(message);
    this.name = 'DismissReviewRequestError';
  }
}

/** Dismisses the caller's open review request on an artifact (ptone/scion#9306). */
export async function dismissReviewRequest(
  id: string,
  note?: string
): Promise<DismissReviewRequestResponse> {
  const payload: DismissReviewRequestBody = {};
  if (note !== undefined && note !== '') {
    payload.note = note;
  }
  const res = await apiFetch(`${artifactPath(id)}/review-request/dismiss`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(payload),
  });
  if (!res.ok) {
    let code = '';
    try {
      const body = (await res.clone().json()) as {
        code?: string;
        error?: { code?: string };
      };
      if (typeof body?.error?.code === 'string') code = body.error.code;
      else if (typeof body?.code === 'string') code = body.code;
    } catch {
      // non-JSON error body
    }
    throw new DismissReviewRequestError(
      await extractApiError(res, `HTTP ${res.status}`),
      res.status,
      code
    );
  }
  return (await res.json()) as DismissReviewRequestResponse;
}

/**
 * Changes an artifact: expiresAt sets its expiry (null clears it), scopeRef
 * moves it to another home project.
 */
export async function patchArtifact(
  id: string,
  change: { expiresAt?: string | null; scopeRef?: string }
): Promise<PatchArtifactResponse> {
  return okJSON(
    await apiFetch(artifactPath(id), {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(change),
    })
  );
}

/** The absolute URL of a share link from the hub-relative path it was created with. */
export function shareLinkUrl(path: string, origin: string): string {
  return new URL(path, origin).toString();
}

/**
 * The link to show and copy for a created share link: the hub's shareUrl on
 * its content host when it sent one, otherwise the hub-relative url
 * made absolute on origin.
 */
export function createdLinkUrl(
  created: Pick<CreateLinkResponse, 'url' | 'shareUrl'>,
  origin: string
): string {
  return created.shareUrl || shareLinkUrl(created.url, origin);
}

/**
 * The URL to open in a new tab for an HTML artifact view: the hub's
 * content-host viewUrl when it is a valid http(s) URL, otherwise the
 * hub-relative url.
 */
export function newTabViewUrl(
  view: Pick<ViewResponse, 'url' | 'viewUrl'> | null | undefined
): string {
  if (!view) return '';
  if (view.viewUrl && /^https?:\/\//i.test(view.viewUrl)) {
    try {
      const parsed = new URL(view.viewUrl);
      if (parsed.protocol === 'https:' || parsed.protocol === 'http:') {
        return view.viewUrl;
      }
    } catch {
      // Fall back to the hub-relative view URL.
    }
  }
  return view.url;
}

/**
 * What setting the artifact's expiry to expiresAt (null: kept until
 * deleted) would cut: the unexpired links that would end before their own
 * expiry, and the grants deleted with the artifact. Mirrors the counts the
 * hub returns from PATCH.
 */
export function expiryImpact(
  expiresAt: Date | null,
  links: readonly ShareLink[],
  grants: readonly ArtifactGrant[],
  now: Date
): { linksCutShort: number; grantsRemoved: number } {
  if (!expiresAt) return { linksCutShort: 0, grantsRemoved: 0 };
  let linksCutShort = 0;
  for (const l of links) {
    const end = new Date(l.expiresAt);
    if (end > now && expiresAt < end) linksCutShort++;
  }
  return { linksCutShort, grantsRemoved: grants.length };
}

// ---------------------------------------------------------------------------
// Artifact references in chat messages (ptone/scion#3224)
// ---------------------------------------------------------------------------

/**
 * Message metadata key the composer sends artifact references in: a JSON
 * array of scion://artifact/<id>[@<seq>] strings. The hub keeps only those
 * the sender can read.
 */
export const ARTIFACTS_METADATA_KEY = 'artifacts';

/** Most artifact references one message may carry (hub limit). */
export const MAX_MESSAGE_ARTIFACTS = 10;

/**
 * One artifact reference on a message, as the hub resolved it for the
 * viewer (chat history `messageArtifacts`, send response `artifacts`).
 * When available is false the viewer cannot read it (or it is gone) and
 * only ref, id and seq are set.
 */
export interface MessageArtifactRef {
  ref: string;
  id: string;
  seq?: number;
  available: boolean;
  title?: string;
  version?: number;
  ownerKind?: string;
  ownerRef?: string;
  ownerName?: string;
}

/** Canonical reference string of an artifact, pinned to seq when seq > 0. */
export function formatArtifactRef(id: string, seq?: number): string {
  return seq && seq > 0 ? `scion://artifact/${id}@${seq}` : `scion://artifact/${id}`;
}

/** Canonical reference string of a chat attachment (ptone/scion#4599). */
export function formatAttachmentRef(id: string): string {
  return `scion://attachment/${id}`;
}

/**
 * Matches a canonical `scion://attachment/<uuid>` reference in plain text
 * (36-char UUID, matching `pkg/artifacts/api.go:ParseAttachmentRef`).
 */
export const ATTACHMENT_REF_PATTERN =
  /scion:\/\/attachment\/([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})(?![\w@-])/g;

/**
 * Parses an exact `scion://attachment/<36-char-uuid>` reference and returns
 * its lowercase UUID, or `null` for any other string.
 */
export function parseAttachmentRef(ref: string): string | null {
  const m =
    /^scion:\/\/attachment\/([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$/.exec(
      ref.trim()
    );
  return m ? m[1].toLowerCase() : null;
}

/**
 * Matches `owner/repo#123` shortform GitHub issue/PR references using a
 * Safari-safe captured boundary (no regex lookbehind).
 */
export const GITHUB_REF_REGEX =
  /(^|[^\p{L}\p{N}_/.-])([A-Za-z0-9][A-Za-z0-9-]{0,38})\/(?!\.+#)([A-Za-z0-9._-]+)#(\d+)(?![\p{L}\p{N}_])/gu;

/** Known filenames that should be linked/indexed even without a file extension. */
export const EXTENSIONLESS_FILES = new Set([
  'makefile',
  'dockerfile',
  'license',
  'readme',
  'changelog',
  'gemfile',
  'rakefile',
  'procfile',
  'vagrantfile',
  'justfile',
  'taskfile',
  'caddyfile',
]);

/**
 * Matches `/scion-volumes/...` and `/workspace/...` container paths (which
 * includes the in-workspace shared-dir mount `/workspace/.scion-volumes/...`).
 */
export const CONTAINER_PATH_PATTERN =
  /(?:\/scion-volumes\/[a-zA-Z0-9_.-]*[a-zA-Z0-9_-](?:\/[a-zA-Z0-9_.-]*[a-zA-Z0-9_-])*|\/workspace\/(?:\.scion-volumes\/[a-zA-Z0-9_.-]*[a-zA-Z0-9_-](?:\/[a-zA-Z0-9_.-]*[a-zA-Z0-9_-])*|[a-zA-Z0-9_.-]*[a-zA-Z0-9_-](?:\/[a-zA-Z0-9_.-]*[a-zA-Z0-9_-])*))/g;

/**
 * True when a matched container-path's last segment looks like a real file:
 * it has an extension, or is a well-known extensionless filename.
 */
export function isRecognizedFilePath(path: string): boolean {
  const lastSegment = path.split('/').pop() || '';
  return lastSegment.includes('.') || EXTENSIONLESS_FILES.has(lastSegment.toLowerCase());
}

export interface PathLinkTarget {
  kind: 'workspace' | 'shared-dir';
  /** Shared-directory name (only for kind === 'shared-dir'). */
  dirName?: string;
  /** File path within the workspace or shared directory. */
  filePath: string;
}

const ENCODED_DANGEROUS_BYTE = /%(?:2e|2f|5c)/i;
const DISALLOWED_PATH_CHARS = /[?#\\]/;

/**
 * True when `path` is safe to treat as a real file path: non-empty, every
 * `/`-separated segment is a real single component (not empty, not `.` or
 * `..`), and it contains no raw or percent-encoded traversal/route-changing
 * character.
 */
export function hasOnlySafePathSegments(path: string): boolean {
  if (path === '' || DISALLOWED_PATH_CHARS.test(path) || ENCODED_DANGEROUS_BYTE.test(path)) {
    return false;
  }
  return path.split('/').every((seg) => seg !== '' && seg !== '.' && seg !== '..');
}

/**
 * True when `id` is safe to place as a single, exact URL path segment on its
 * own — stricter than {@link hasOnlySafePathSegments}, which permits internal
 * `/` separators.
 */
export function hasOnlySafeSingleSegment(id: string): boolean {
  if (
    id === '' ||
    id.includes('/') ||
    DISALLOWED_PATH_CHARS.test(id) ||
    ENCODED_DANGEROUS_BYTE.test(id)
  ) {
    return false;
  }
  return id !== '.' && id !== '..';
}

/**
 * Parse a container path into the API type and parameters.
 *
 * Supported patterns:
 *   /scion-volumes/{dirName}/{filePath}       -> shared-dir
 *   /workspace/.scion-volumes/{dirName}/{fp}   -> shared-dir (in-workspace mount)
 *   /workspace/{filePath}                      -> workspace
 */
export function parseContainerPath(containerPath: string): PathLinkTarget | null {
  const sharedDirMatch = containerPath.match(/^\/scion-volumes\/([^/]+)(?:\/(.+))?$/);
  if (sharedDirMatch) {
    const dirName = sharedDirMatch[1];
    const filePath = sharedDirMatch[2] || '';
    if (!hasOnlySafePathSegments(dirName) || !hasOnlySafePathSegments(filePath)) return null;
    return { kind: 'shared-dir', dirName, filePath };
  }

  const inWorkspaceMatch = containerPath.match(
    /^\/workspace\/\.scion-volumes\/([^/]+)(?:\/(.+))?$/
  );
  if (inWorkspaceMatch) {
    const dirName = inWorkspaceMatch[1];
    const filePath = inWorkspaceMatch[2] || '';
    if (!hasOnlySafePathSegments(dirName) || !hasOnlySafePathSegments(filePath)) return null;
    return { kind: 'shared-dir', dirName, filePath };
  }

  const workspaceMatch = containerPath.match(/^\/workspace\/(.+)$/);
  if (workspaceMatch) {
    const filePath = workspaceMatch[1];
    if (!hasOnlySafePathSegments(filePath)) return null;
    return { kind: 'workspace', filePath };
  }

  return null;
}

/** Request body for POST /api/v1/artifacts with fromAttachment (ptone/scion#4599). */
export interface PublishFromAttachmentRequest {
  /** Attachment ID or canonical scion://attachment/<id> reference. */
  fromAttachment: string;
  /** Target home project ID. */
  scopeRef: string;
  /** Optional artifact title; defaults to the attachment file name on the hub. */
  title?: string;
  /** Optional stable key; appends a new version when an artifact with that key exists. */
  key?: string;
  /** Optional version note. */
  note?: string;
}

/**
 * Publishes an existing chat attachment as an artifact (or appends a new
 * version to an existing keyed artifact) by reference, copying no blob bytes.
 */
export async function publishFromAttachment(
  req: PublishFromAttachmentRequest
): Promise<ArtifactResponse> {
  const body: Record<string, string> = {
    fromAttachment: req.fromAttachment,
    scopeRef: req.scopeRef,
  };
  if (req.title?.trim()) body.title = req.title.trim();
  if (req.key?.trim()) body.key = req.key.trim();
  if (req.note?.trim()) body.note = req.note.trim();

  const res = await apiFetch('/api/v1/artifacts', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  const refused = await reviewOpenError(res);
  if (refused) throw refused;
  return okJSON<ArtifactResponse>(res);
}

/**
 * Orders a message's artifact references by where each artifact first
 * appears in the message text (the CLI adds the reference URLs to the text
 * in send order). References whose artifact the text does not name, such
 * as those attached in the web composer, keep their relative order after
 * the others: send order right after sending, artifact id order in
 * history, which is the order the hub returns them in.
 */
export function orderArtifactRefs(
  refs: readonly MessageArtifactRef[],
  body: string
): MessageArtifactRef[] {
  const lower = body.toLowerCase();
  const indexed = refs.map((r, i) => {
    const at = lower.indexOf(`scion://artifact/${r.id.toLowerCase()}`);
    return { r, i, at: at < 0 ? Number.MAX_SAFE_INTEGER : at };
  });
  indexed.sort((a, b) => a.at - b.at || a.i - b.i);
  return indexed.map((x) => x.r);
}

export interface ArtifactChangeEvent {
  type: 'init' | 'version' | 'reconnect' | 'revoked';
  currentSeq?: number | undefined;
  reason?: string | undefined;
}

export interface ArtifactChangesSubscription {
  close(): void;
}

/**
 * Subscribes to live version changes for an artifact via
 * GET /api/v1/artifacts/{id}/changes?afterSeq=N (ptone/scion#12794).
 */
export function subscribeArtifactChanges(
  artifactId: string,
  afterSeq: number,
  onEvent: (ev: ArtifactChangeEvent) => void,
  onError?: () => void
): ArtifactChangesSubscription {
  if (typeof EventSource === 'undefined') {
    onError?.();
    return { close: () => undefined };
  }
  const safeAfterSeq = Number.isFinite(afterSeq) && afterSeq > 0 ? Math.floor(afterSeq) : 0;
  const url = `${artifactPath(artifactId)}/changes?afterSeq=${encodeURIComponent(String(safeAfterSeq))}`;
  const es = new EventSource(url, { withCredentials: true });
  let closed = false;

  const handle =
    (type: ArtifactChangeEvent['type']) =>
    (e: Event): void => {
      if (closed) return;
      const me = e as MessageEvent<string>;
      try {
        const data = JSON.parse(me.data || '{}') as {
          currentSeq?: number;
          reason?: string;
        };
        onEvent({
          type,
          currentSeq: typeof data.currentSeq === 'number' ? data.currentSeq : undefined,
          reason: typeof data.reason === 'string' ? data.reason : undefined,
        });
      } catch {
        // ignore malformed frame
      }
    };

  es.addEventListener('init', handle('init'));
  es.addEventListener('version', handle('version'));
  es.addEventListener('reconnect', handle('reconnect'));
  es.addEventListener('revoked', handle('revoked'));
  es.onerror = (): void => {
    if (!closed) {
      onError?.();
    }
  };

  return {
    close(): void {
      closed = true;
      es.close();
    },
  };
}
