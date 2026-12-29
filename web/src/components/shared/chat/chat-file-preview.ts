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
 * Reusable file/attachment preview dialog, shared by the thread's path-link
 * overlay and the message attachment overlay.
 *
 * A single `<scion-chat-file-preview>` instance renders an `sl-dialog` for
 * either an attachment (`GET /api/v1/chat/attachments/{id}`) or a resolved
 * container path (`buildFileApiUrl`), with one shared image/text/markdown/code
 * renderer for both. It owns its own loading/error/download state so callers
 * only ever set or clear `.target`.
 *
 * Each `target` change starts a new "generation" and a fresh
 * `AbortController`; a response for a superseded generation is discarded
 * without ever touching state — never rewritten into an error, since a
 * cancelled or superseded load is not a failure of the load the user is
 * currently waiting on. Object URLs created for image previews are revoked
 * on replacement, close and disconnect.
 * The image is reloaded after reconnect, as disconnect revokes its URL.
 */

import { LitElement, html, css, nothing, type PropertyValues } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { apiFetch, extractApiError } from '../../../client/api.js';
import { getLanguageFromPath } from '../code-editor.js';
import {
  buildAttachmentApiUrl,
  buildAttachmentDownloadUrl,
  buildFileApiUrl,
  buildGcsObjectApiUrl,
  buildCloudConsoleUrl,
  isImageFileName,
  isGcsImageContentType,
  isGcsImageExtension,
  isMarkdownFileName,
  isLikelyTextFileName,
  isLikelyTextMime,
  isLikelyBinaryFileName,
  baseMimeType,
  TEXT_PREVIEW_MAX_BYTES,
  type PathLinkTarget,
} from '../../../utils/chat-file-links.js';
import {
  ATTACHMENT_ARTIFACTS_FLAG,
  artifactDownloadUrl,
  artifactFileUrl,
  newTabViewUrl,
  artifactPagePath,
  baseName,
  formatArtifactRef,
  formatAttachmentRef,
  isInlineType,
  isRemoteFile,
  rendererFor,
  type ArtifactFile,
  type ArtifactResponse,
  type ViewResponse,
} from '../../../client/artifacts.js';
import { ARTIFACTS_APPS_FLAG, isFeatureEnabled } from '../../../utils/feature-flags.js';
import { principalLabel, principalName, projectName } from '../../../client/principal-names.js';
import {
  describeCompactAppFeedback,
  loadArtifactAppModule,
  type ArtifactAppController,
  type ArtifactAppStateSnapshot,
} from '../../artifact-app/app-loader.js';
import '../code-editor.js';
import '../markdown-preview.js';
import '../artifact-markdown-frame.js';
import { isStandaloneMode, STANDALONE_DISPLAY_QUERY } from '../../../client/viewport.js';
import type {
  StandaloneArtifactAppContext,
  StandaloneArtifactViewTarget,
} from '../artifact-standalone-view.js';
import type { ArtifactPreviewOpenDetail } from '../../../client/artifact-preview.js';
import {
  HtmlLinkBridge,
  renderUntrustedViewFrame,
  untrustedViewFrameStyles,
} from '../untrusted-view-frame.js';
import { copyToClipboard, showCopyFailedToast } from '../../../utils/clipboard.js';

/** An attachment target, addressed by its opaque attachment ID. */
export interface AttachmentPreviewTarget {
  kind: 'attachment';
  id: string;
  /** Optional when opened from a bare scion://attachment/<id> reference; resolved from response headers. */
  name?: string;
  mime?: string;
  size?: number;
}

/** A resolved container-path target, addressed by project + parsed location. */
export interface PathPreviewTarget {
  kind: 'path';
  projectId: string;
  containerPath: string;
  location: PathLinkTarget;
  name: string;
}

/**
 * A gs:// object target, addressed by the message whose body the URI
 * appeared in (the hub derives the sender's SA from that message
 * server-side) plus the bucket/object parsed from the link.
 */
export interface GcsPreviewTarget {
  kind: 'gcs';
  messageId: string;
  bucket: string;
  object: string;
  name: string;
}

/**
 * An artifact reference (ptone/scion#3224, D23), addressed by id and, when
 * the reference pins one, version. The dialog loads it under the viewer's
 * own access; name is a placeholder title until the metadata arrives.
 */
export interface ArtifactPreviewTarget {
  kind: 'artifact';
  id: string;
  /** Pinned version, or 0 for the current one. */
  seq: number;
  name: string;
  /**
   * Optional file path within the version to preview instead of the entry
   * file (e.g., when opened from the artifact page's Files tab).
   */
  filePath?: string;
}

/** What `<scion-chat-file-preview>` renders: an attachment, a resolved path, a gs:// object or an artifact. */
export type PreviewTarget =
  | AttachmentPreviewTarget
  | PathPreviewTarget
  | GcsPreviewTarget
  | ArtifactPreviewTarget;

/** Shown for an artifact the viewer cannot read, the same as for one that does not exist. */
export const ARTIFACT_UNAVAILABLE_MESSAGE =
  "This artifact doesn't exist or you don't have access to it.";

/** Shown for an attachment the viewer cannot read, the same as for one that does not exist. */
export const ATTACHMENT_UNAVAILABLE_MESSAGE =
  "This attachment doesn't exist or you don't have access to it.";

/** Shown for a container file the viewer cannot read, the same as for one that does not exist. */
export const FILE_UNAVAILABLE_MESSAGE = "This file doesn't exist or you don't have access to it.";

const MAX_ATTACHMENT_FILENAME_LEN = 255;

/**
 * Extracts and sanitizes a display/download filename from a `Content-Disposition`
 * header (`filename*=` RFC 5987 UTF-8 or `filename=`), falling back to
 * `attachment-<prefix>` on missing, malformed, traversal, or control-only input.
 */
export function extractAttachmentFilename(header: string | null, fallbackId: string): string {
  const fallback = `attachment-${fallbackId.slice(0, 8)}`;
  if (!header) return fallback;

  let raw: string | null = null;

  // Prefer RFC 5987 filename*=UTF-8''...
  const starMatch = /filename\*\s*=\s*(?:[^';\s]*)'[^']*'([^;\s]+)/i.exec(header);
  if (starMatch) {
    const encoded = starMatch[1].replace(/^"|"$/g, '');
    try {
      raw = decodeURIComponent(encoded);
    } catch {
      raw = null;
    }
  }

  // Fallback to filename="..." or filename=...
  if (raw === null) {
    const quotedMatch = /filename\s*=\s*"((?:\\.|[^"\\])*)"/i.exec(header);
    if (quotedMatch) {
      raw = quotedMatch[1].replace(/\\(["\\])/g, '$1');
    } else {
      const bareMatch = /filename\s*=\s*([^;\s]+)/i.exec(header);
      if (bareMatch) {
        raw = bareMatch[1];
      }
    }
  }

  if (raw === null) return fallback;

  // Take basename across both POSIX and Windows path separators, strip control
  // and bidi/format characters, cap length, and reject empty / dot segments.
  const base = raw.split(/[/\\]/).pop() ?? '';
  const cleaned = base
    .replace(/[\p{Cc}\p{Cf}]/gu, '')
    .trim()
    .slice(0, MAX_ATTACHMENT_FILENAME_LEN);
  if (!cleaned || cleaned === '.' || cleaned === '..') {
    return fallback;
  }
  return cleaned;
}

/** Shown for an artifact whose entry file the dialog does not render. */
const ARTIFACT_NOT_PREVIEWABLE_MESSAGE =
  "This artifact can't be shown here. Open it in the artifact viewer.";

/** What the dialog learned about an artifact target once its metadata loaded. */
interface ArtifactInfo {
  title: string;
  version: number;
  entry: string;
  pageUrl: string;
  /** Whether version is the artifact's current version. */
  current: boolean;
  /** The artifact's owner and home project, named in the footer. */
  ownerKind: string;
  ownerRef: string;
  homeProject: string;
  /** Home project ID when scopeKind === 'project' and not deleted; used for container-path links. */
  homeProjectId: string;
  /**
   * Set for a Markdown entry. Artifact Markdown is rendered only through
   * the artifact viewer's sandboxed frame (`<scion-artifact-markdown-frame>`),
   * which keeps every image on the hub; these are the frame's inputs.
   */
  markdown?: { id: string; seq: number; files: ArtifactFile[] };
  /**
   * Set for an HTML entry. Artifact HTML is rendered only through a view
   * minted for the version, in the artifact page's own untrusted view frame
   * (shared/untrusted-view-frame.ts); its bytes are never fetched here.
   */
  htmlView?: {
    id: string;
    seq: number;
    url: string;
    viewUrl?: string;
    expiresAt: string;
    remoteImages: boolean;
    app?: StandaloneArtifactAppContext | undefined;
  };
  /**
   * Set when previewing a specific file of the artifact (Files tab), so the
   * footer offers raw/download actions for that file rather than "Open in
   * artifact viewer".
   */
  fileMode?: {
    rawUrl: string;
    streamUrl: string;
    mediaType: string;
    downloadUrl: string;
    downloadName: string;
    inline: boolean;
  };
}

/** Maximum delay `setTimeout` accepts before overflowing 32-bit signed int and firing immediately. */
const MAX_TIMER_MS = 2 ** 31 - 1;

/** Image MIME types rendered inline (mirrors chat-message.ts's IMAGE_MIMES). */
const IMAGE_MIMES = new Set(['image/jpeg', 'image/png', 'image/gif', 'image/webp']);

interface LoadState {
  status: 'loading' | 'ready' | 'error';
  isImage: boolean;
  isMarkdown: boolean;
  isBinary: boolean;
  content?: string;
  objectUrl?: string;
  error?: string;
  /** The failed response's HTTP status, for a gcs target only. */
  errorStatus?: number;
  /** Show the "Open in Cloud Console" fallback for this error (every gcs error except 400). */
  showConsoleLink?: boolean;
  /**
   * Overrides the generic `isBinary` placeholder text below — set only for a
   * gcs target, which distinguishes "not a previewable type" from "too large
   * to preview inline" (an attachment/path target has neither distinction:
   * every one of its `isBinary` states uses the shared generic text).
   */
  binaryMessage?: string;
  /** Artifact target only: resolved metadata, once loaded. */
  artifact?: ArtifactInfo;
  /** The viewer cannot read the resource (or it is gone); suppresses Retry and Download. */
  unavailable?: boolean;
  /** Resolved attachment metadata from response headers (for ID-only attachment targets). */
  resolvedName?: string;
  resolvedMime?: string;
  resolvedSize?: number;
}

/** A gcs target whose response is application/octet-stream, or an image/* type that does not take the image path. */
const GCS_CANNOT_PREVIEW_MESSAGE = "This file can't be previewed.";

/**
 * A gcs target whose Content-Length exceeds TEXT_PREVIEW_MAX_BYTES, aborted
 * before the response body is read.
 */
const GCS_TOO_LARGE_INLINE_MESSAGE = 'This file is too large to preview inline.';

/** The generic placeholder for every attachment/path `isBinary` state. */
const GENERIC_CANNOT_PREVIEW_MESSAGE =
  "This file can't be shown here — it's too large or not a previewable type. Use the Download button.";

const IDLE_STATE: LoadState = {
  status: 'loading',
  isImage: false,
  isMarkdown: false,
  isBinary: false,
};

/**
 * The base API URL used to fetch a target's raw bytes (no `?view=` /
 * `?format=` / `?download=` suffix). Throws for an unsafe target — see
 * `buildAttachmentApiUrl`/`buildFileApiUrl`/`buildGcsObjectApiUrl` — so every
 * caller must be prepared for that, not just the ones already inside a
 * try/catch.
 */
function apiUrlFor(target: PreviewTarget): string {
  if (target.kind === 'artifact')
    throw new Error('apiUrlFor: artifact targets load their own URLs');
  if (target.kind === 'attachment') return buildAttachmentApiUrl(target.id);
  if (target.kind === 'gcs')
    return buildGcsObjectApiUrl(target.messageId, target.bucket, target.object);
  return buildFileApiUrl(target.projectId, target.location);
}

/**
 * The forced-attachment download URL for a target's Download button.
 * Attachment targets carry `?download=1` so the hub responds with
 * `Content-Disposition: attachment` (including on cross-origin object-storage
 * redirects, ptone/scion#9913); gcs and workspace/shared-dir routes already
 * send `Content-Disposition: attachment` by default.
 */
function downloadUrlFor(target: PreviewTarget): string {
  if (target.kind === 'artifact')
    throw new Error('downloadUrlFor: artifact targets load their own URLs');
  if (target.kind === 'attachment') return buildAttachmentDownloadUrl(target.id);
  if (target.kind === 'gcs')
    return buildGcsObjectApiUrl(target.messageId, target.bucket, target.object);
  return buildFileApiUrl(target.projectId, target.location);
}

/**
 * The query that asks the hub to serve an attachment's bytes itself. On a hub
 * whose attachments live in object storage, the attachment route otherwise
 * answers with a redirect to a signed object-store URL, which `fetch()`
 * cannot follow because it is cross-origin. The legacy attachment route
 * ignores it. Plain links (download, `<img src>`) keep the redirect.
 */
const ATTACHMENT_STREAM_QUERY = 'stream=1';

/** Classify a non-OK response into a short, actionable message. */
async function describeHttpError(res: Response): Promise<string> {
  return extractApiError(res, `Failed to load file (HTTP ${res.status})`);
}

function isUnavailableStatus(status: number): boolean {
  return status === 401 || status === 403 || status === 404;
}

/**
 * Classify a non-OK response from the gcs endpoint into one of the fixed,
 * uniform error texts, plus whether the Cloud Console fallback applies
 * (every state here except 400 — the malformed-request case, which
 * the viewer's own Google identity in the console can't fix either).
 */
async function describeGcsHttpError(
  res: Response
): Promise<{ message: string; showConsoleLink: boolean }> {
  switch (res.status) {
    case 400:
      return { message: "This link isn't a valid gs:// URL.", showConsoleLink: false };
    case 403:
    case 404:
      return {
        message:
          "This object isn't available. It may not exist, or the agent that posted it can't access it.",
        showConsoleLink: true,
      };
    case 429:
      return { message: 'Too many requests, try again shortly.', showConsoleLink: true };
    case 413: {
      let limitMb = '10';
      let sizeText = 'unknown size';
      try {
        const parsed = (await res.json()) as {
          error?: { details?: { size?: number; limit?: number } };
        };
        const details = parsed.error?.details;
        if (typeof details?.limit === 'number') {
          limitMb = (details.limit / (1024 * 1024)).toFixed(1);
        }
        if (typeof details?.size === 'number') {
          sizeText = `${(details.size / (1024 * 1024)).toFixed(1)} MB`;
        }
      } catch {
        // Use the defaults above.
      }
      return {
        message: `This object is too large to open here (${sizeText}, limit ${limitMb} MB).`,
        showConsoleLink: true,
      };
    }
    case 502:
      return { message: "Couldn't fetch this object right now.", showConsoleLink: true };
    default:
      return {
        message: await extractApiError(res, `Failed to load object (HTTP ${res.status})`),
        showConsoleLink: true,
      };
  }
}

@customElement('scion-chat-file-preview')
export class ScionChatFilePreview extends LitElement {
  /** The attachment or path to preview, or null to render nothing. */
  @property({ attribute: false })
  target: PreviewTarget | null = null;

  @state() private loadState: LoadState = IDLE_STATE;

  /** Markdown source/preview toggle, per target (only ever one target open at a time). */
  @state() private showSource = false;

  @state() private copied = false;

  /** The signed-in user's id; an artifact they own shows "You" as owner. */
  @property()
  currentUserId = '';

  /**
   * Opt-in flag enabling the "Save as artifact…" footer action for attachment
   * targets. Defaults to false so standalone previews (e.g. quick-palette
   * recent files in chat.ts) without a save dialog host never render a dead
   * button (ptone/scion#4599).
   */
  @property({ type: Boolean })
  allowSaveAsArtifact = false;

  /** Whether the caller has publish rights for "Save as artifact…". */
  @property({ type: Boolean })
  canPublishArtifacts = true;

  /** Display names of the open artifact's owner and home project, once looked up. */
  @state() private artifactNames = { owner: '', project: '' };

  /** Whether the current HTML artifact view's short-lived URL has expired. */
  @state() private viewExpired = false;

  /** Whether a Reload view request is currently in flight. */
  @state() private reloadingView = false;

  /** Whether the app is running as an installed standalone PWA (ptone/scion#11723). */
  @state() private standaloneMode = false;

  /** Full-screen in-app artifact view active in standalone mode. */
  @state() private standaloneView: StandaloneArtifactViewTarget | null = null;

  /** Trusted interactive app controller state for HTML app bundles. */
  @state() private appState: ArtifactAppStateSnapshot | null = null;

  private appController: ArtifactAppController | null = null;
  private appMountGen = 0;

  private standaloneOpenGen = 0;

  private standaloneQuery: MediaQueryList | null = null;

  private onStandaloneChange = (): void => {
    this.standaloneMode = isStandaloneMode();
  };

  /** Bumped on every target change; a response is applied only if it still matches. */
  private generation = 0;

  private controller: AbortController | null = null;

  private copyTimer: ReturnType<typeof setTimeout> | null = null;

  private viewTimer: ReturnType<typeof setTimeout> | null = null;

  private htmlLinkBridge = new HtmlLinkBridge({
    getIframe: () =>
      this.loadState.artifact?.htmlView && !this.standaloneView
        ? (this.shadowRoot?.querySelector('.untrusted iframe') as HTMLIFrameElement | null)
        : null,
    isPreviewOpen: () => false,
    onOpenAttachment: (id) => {
      this.handleNestedPreviewOpen({ kind: 'attachment', id });
    },
  });

  /**
   * Set when a disconnect invalidated the loaded state (revoked its object
   * URL or aborted its fetch). A keyed `repeat` move detaches and
   * re-attaches this same instance with an unchanged `target`, so without
   * this the reconnected dialog would render the revoked `blob:` URL.
   */
  private reloadOnConnect = false;

  override connectedCallback(): void {
    super.connectedCallback();
    this.htmlLinkBridge.attach();
    this.standaloneMode = isStandaloneMode();
    if (typeof window.matchMedia === 'function') {
      this.standaloneQuery = window.matchMedia(STANDALONE_DISPLAY_QUERY);
      this.standaloneQuery.addEventListener?.('change', this.onStandaloneChange);
    }
    if (this.reloadOnConnect) {
      this.requestUpdate();
    } else if (this.loadState.status === 'ready' && this.loadState.artifact?.htmlView) {
      this.scheduleViewExpiry(this.loadState.artifact.htmlView.expiresAt, this.generation);
    }
  }

  override willUpdate(changed: PropertyValues<this>): void {
    if (this.reloadOnConnect && this.isConnected && !changed.has('target')) {
      this.reloadOnConnect = false;
      void this.load();
    }
    if (changed.has('target')) {
      this.reloadOnConnect = false;
      this.showSource = false;
      this.copied = false;
      this.standaloneOpenGen++;
      this.standaloneView = null;
      this.teardownArtifactApp('target_change');
      this.htmlLinkBridge.reset();
      // `copied` is already reset above, so a timer still pending from the
      // previous target no longer has anything of its own to reset — clear
      // it anyway so it doesn't linger as a scheduled callback for a target
      // that's no longer showing.
      this.clearCopyTimer();
      void this.load();
    }
  }

  override disconnectedCallback(): void {
    this.htmlLinkBridge.detach();
    this.standaloneQuery?.removeEventListener?.('change', this.onStandaloneChange);
    this.standaloneQuery = null;
    this.standaloneOpenGen++;
    this.standaloneView = null;
    this.teardownArtifactApp('unmount');
    super.disconnectedCallback();
    // Revoking/aborting leaves nothing usable to show, so drop the state and
    // reload it if this instance is ever reconnected.
    const invalidated =
      !!this.loadState.objectUrl || this.loadState.status === 'loading' || this.reloadingView;
    this.controller?.abort();
    this.revokeObjectUrl();
    this.clearViewTimer();
    if (invalidated) {
      // Discard any in-flight load: a blob() continuation already queued
      // would otherwise create an object URL nothing ever revokes.
      this.generation++;
      this.reloadOnConnect = this.target !== null;
      this.loadState = IDLE_STATE;
      this.viewExpired = false;
      this.reloadingView = false;
    }
    // A copy-feedback timer is a plain JS timer, not tied to the element's
    // connection state, so it keeps running after disconnect regardless.
    // Clearing it alone isn't enough: once cleared, nothing would ever
    // reset `copied` back to false, so a reconnect of this same instance
    // (its state, including `copied`, survives a disconnect) would show
    // "Copied!" indefinitely, however soon or late that reconnect happens.
    // Resetting `copied` here directly is the state that's safe no matter
    // when — or whether — a reconnect follows.
    this.clearCopyTimer();
    this.copied = false;
  }

  private revokeObjectUrl(): void {
    if (this.loadState.objectUrl) {
      URL.revokeObjectURL(this.loadState.objectUrl);
    }
  }

  private clearCopyTimer(): void {
    if (this.copyTimer) {
      clearTimeout(this.copyTimer);
      this.copyTimer = null;
    }
  }

  private clearViewTimer(): void {
    if (this.viewTimer) {
      clearTimeout(this.viewTimer);
      this.viewTimer = null;
    }
  }

  /**
   * Tracks when an HTML artifact's short-lived view URL expires: marks it
   * expired once `expiresAt` passes so the dialog offers Reload view without
   * automatically reloading a page the reader may be interacting with.
   */
  private scheduleViewExpiry(expiresAt: string, gen: number): void {
    this.clearViewTimer();
    const left = Date.parse(expiresAt) - Date.now();
    // setTimeout fires at once for delays over 2^31-1 ms; views last far
    // less than that, so a longer delay is simply not scheduled.
    if (!Number.isFinite(left) || left > MAX_TIMER_MS) {
      this.viewExpired = false;
      return;
    }
    if (left <= 0) {
      this.viewExpired = true;
      this.teardownArtifactApp('capability_expired');
      if (this.standaloneView?.kind === 'html') {
        this.standaloneOpenGen++;
        this.standaloneView = null;
      }
      return;
    }
    this.viewExpired = false;
    this.viewTimer = setTimeout(() => {
      this.viewTimer = null;
      if (gen === this.generation) {
        this.viewExpired = true;
        this.teardownArtifactApp('capability_expired');
        if (this.standaloneView?.kind === 'html') {
          this.standaloneOpenGen++;
          this.standaloneView = null;
        }
      }
    }, left);
  }

  private async load(): Promise<void> {
    this.controller?.abort();
    this.revokeObjectUrl();
    this.clearViewTimer();
    this.viewExpired = false;
    this.reloadingView = false;
    const gen = ++this.generation;
    const target = this.target;

    if (!target) {
      this.loadState = IDLE_STATE;
      return;
    }
    if (target.kind === 'artifact') {
      this.artifactNames = { owner: '', project: '' };
      await this.loadArtifact(target, gen);
      // Names are looked up only for an artifact the dialog shows; an
      // unavailable one reads the same as a missing one.
      const shown = this.loadState;
      if (gen === this.generation && shown.artifact && !shown.unavailable) {
        this.loadArtifactNames(shown.artifact, gen);
      }
      return;
    }

    const isIdOnlyAttachment = target.kind === 'attachment' && !target.mime;
    const targetName =
      target.kind === 'attachment'
        ? target.name || `attachment-${target.id.slice(0, 8)}`
        : target.name;

    // A gcs target (or ID-only attachment) is never classified as an image
    // before the fetch: doing so requires inspecting the response headers.
    const isImage =
      target.kind === 'attachment'
        ? !isIdOnlyAttachment && IMAGE_MIMES.has(baseMimeType(target.mime ?? ''))
        : target.kind === 'gcs'
          ? false
          : isImageFileName(targetName);
    const isMarkdown = !isImage && !isIdOnlyAttachment && isMarkdownFileName(targetName);

    let baseUrl: string;
    try {
      baseUrl = apiUrlFor(target);
    } catch {
      this.loadState = {
        status: 'error',
        isImage,
        isMarkdown,
        isBinary: false,
        error: "This file link can't be opened.",
      };
      return;
    }

    // ID-only attachment path (bare scion://attachment/<id>): single GET with
    // header inspection + controller.abort() on binary or oversized responses.
    if (isIdOnlyAttachment) {
      this.loadState = { status: 'loading', isImage: false, isMarkdown: false, isBinary: false };
      const controller = new AbortController();
      this.controller = controller;
      try {
        const res = await apiFetch(`${baseUrl}?${ATTACHMENT_STREAM_QUERY}`, {
          signal: controller.signal,
          authErrors: 'caller',
        });
        if (gen !== this.generation) return;
        if (!res.ok) {
          if (isUnavailableStatus(res.status)) {
            this.loadState = {
              status: 'error',
              isImage: false,
              isMarkdown: false,
              isBinary: false,
              unavailable: true,
              error: ATTACHMENT_UNAVAILABLE_MESSAGE,
            };
            return;
          }
          this.loadState = {
            status: 'error',
            isImage: false,
            isMarkdown: false,
            isBinary: false,
            error: await describeHttpError(res),
          };
          return;
        }

        const mime =
          baseMimeType(res.headers.get('content-type') ?? 'application/octet-stream') ||
          'application/octet-stream';
        const resolvedName =
          target.name?.trim() ||
          extractAttachmentFilename(res.headers.get('content-disposition'), target.id);
        const contentLengthHeader = res.headers.get('content-length');
        const parsedLen = contentLengthHeader !== null ? parseInt(contentLengthHeader, 10) : NaN;
        const contentLength = Number.isFinite(parsedLen) && parsedLen >= 0 ? parsedLen : null;
        const resolvedMeta = {
          resolvedName,
          resolvedMime: mime,
          ...(contentLength !== null ? { resolvedSize: contentLength } : {}),
        };

        if (IMAGE_MIMES.has(mime)) {
          const blob = await res.blob();
          if (gen !== this.generation) return;
          this.loadState = {
            status: 'ready',
            isImage: true,
            isMarkdown: false,
            isBinary: false,
            objectUrl: URL.createObjectURL(blob),
            ...resolvedMeta,
          };
          return;
        }

        const recognizedText =
          isLikelyTextMime(mime) ||
          (mime === 'application/octet-stream' && isLikelyTextFileName(resolvedName));
        if (!recognizedText) {
          controller.abort();
          this.loadState = {
            status: 'ready',
            isImage: false,
            isMarkdown: false,
            isBinary: true,
            ...resolvedMeta,
          };
          return;
        }

        if (contentLength !== null && contentLength > TEXT_PREVIEW_MAX_BYTES) {
          controller.abort();
          this.loadState = {
            status: 'ready',
            isImage: false,
            isMarkdown: false,
            isBinary: true,
            ...resolvedMeta,
          };
          return;
        }

        const content = await res.text();
        if (gen !== this.generation) return;
        if (content.length > TEXT_PREVIEW_MAX_BYTES) {
          this.loadState = {
            status: 'ready',
            isImage: false,
            isMarkdown: false,
            isBinary: true,
            ...resolvedMeta,
          };
          return;
        }
        this.loadState = {
          status: 'ready',
          isImage: false,
          isMarkdown: isMarkdownFileName(resolvedName),
          isBinary: false,
          content,
          ...resolvedMeta,
        };
        return;
      } catch (err) {
        if (gen !== this.generation) return;
        if (err instanceof DOMException && err.name === 'AbortError') return;
        this.loadState = {
          status: 'error',
          isImage: false,
          isMarkdown: false,
          isBinary: false,
          error: err instanceof Error ? err.message : 'Could not reach the server.',
        };
        return;
      }
    }

    // Classify before fetching so binary bytes never reach the code editor.
    const isRecognizedText =
      target.kind === 'attachment'
        ? isLikelyTextMime(target.mime ?? '') ||
          (baseMimeType(target.mime ?? '') === 'application/octet-stream' &&
            isLikelyTextFileName(targetName))
        : target.kind === 'gcs'
          ? true
          : !isLikelyBinaryFileName(targetName);
    if (!isImage && !isRecognizedText) {
      this.loadState = { status: 'ready', isImage, isMarkdown, isBinary: true };
      return;
    }
    this.loadState = { status: 'loading', isImage, isMarkdown, isBinary: false };

    const controller = new AbortController();
    this.controller = controller;

    try {
      if (isImage) {
        const imageUrl =
          target.kind === 'attachment'
            ? `${baseUrl}?view=true&${ATTACHMENT_STREAM_QUERY}`
            : `${baseUrl}?view=true`;
        const res = await apiFetch(imageUrl, {
          signal: controller.signal,
          authErrors: 'caller',
        });
        if (gen !== this.generation) return; // superseded — discard silently
        if (!res.ok) {
          if (isUnavailableStatus(res.status)) {
            this.loadState = {
              status: 'error',
              isImage,
              isMarkdown,
              isBinary: false,
              unavailable: true,
              error:
                target.kind === 'attachment'
                  ? ATTACHMENT_UNAVAILABLE_MESSAGE
                  : FILE_UNAVAILABLE_MESSAGE,
            };
            return;
          }
          this.loadState = {
            status: 'error',
            isImage,
            isMarkdown,
            isBinary: false,
            error: await describeHttpError(res),
          };
          return;
        }
        const blob = await res.blob();
        if (gen !== this.generation) return; // superseded while reading the body
        this.loadState = {
          status: 'ready',
          isImage,
          isMarkdown,
          isBinary: false,
          objectUrl: URL.createObjectURL(blob),
        };
        return;
      }

      // Text/markdown/code path. Attachments serve the raw body directly;
      // container paths use the existing `?format=json` contract, which also
      // reports size so an oversized file can fall back to download-only;
      // the gcs endpoint serves raw bytes directly, classified from its own
      // response headers (see the dedicated gcs branch just below).
      const url =
        target.kind === 'attachment'
          ? `${baseUrl}?${ATTACHMENT_STREAM_QUERY}`
          : target.kind === 'gcs'
            ? baseUrl
            : `${baseUrl}?format=json`;
      const res = await apiFetch(url, {
        signal: controller.signal,
        ...(target.kind === 'attachment' || target.kind === 'path'
          ? { authErrors: 'caller' as const }
          : {}),
      });
      if (gen !== this.generation) return;
      if (!res.ok) {
        if (target.kind === 'gcs') {
          const { message, showConsoleLink } = await describeGcsHttpError(res);
          this.loadState = {
            status: 'error',
            isImage,
            isMarkdown,
            isBinary: false,
            error: message,
            errorStatus: res.status,
            showConsoleLink,
          };
          return;
        }
        if (isUnavailableStatus(res.status)) {
          this.loadState = {
            status: 'error',
            isImage,
            isMarkdown,
            isBinary: false,
            unavailable: true,
            error:
              target.kind === 'attachment'
                ? ATTACHMENT_UNAVAILABLE_MESSAGE
                : FILE_UNAVAILABLE_MESSAGE,
          };
          return;
        }
        this.loadState = {
          status: 'error',
          isImage,
          isMarkdown,
          isBinary: false,
          error: await describeHttpError(res),
        };
        return;
      }

      // A gcs target's real classification is only knowable from the
      // response: the client only ever has the object's name (and so its
      // extension) ahead of the fetch, never its bytes or stored metadata.
      // An application/octet-stream, non-previewable image/*, or
      // over-threshold-by-Content-Length response is never read past its
      // headers: `controller.abort()` cancels the in-flight body download
      // rather than reading it.
      if (target.kind === 'gcs') {
        const contentType = baseMimeType(res.headers.get('content-type') ?? '');

        // Image only if the extension AND the response Content-Type are both
        // one of the four supported raster types — an SVG's extension is
        // never in GCS_IMAGE_EXTENSIONS, so it can never reach this branch
        // regardless of its Content-Type, and a `.png` name whose sniffed
        // bytes are anything else (HTML, BMP, …) falls through to the checks
        // below instead.
        if (isGcsImageContentType(contentType) && isGcsImageExtension(target.name)) {
          const blob = await res.blob();
          if (gen !== this.generation) return; // superseded while reading the body
          this.loadState = {
            status: 'ready',
            isImage: true,
            isMarkdown: false,
            isBinary: false,
            objectUrl: URL.createObjectURL(blob),
          };
          return;
        }

        // Any other image/* response is binary the hub positively
        // identified, so it is never decoded as text.
        if (contentType === 'application/octet-stream' || contentType.startsWith('image/')) {
          controller.abort();
          this.loadState = {
            status: 'ready',
            isImage: false,
            isMarkdown: false,
            isBinary: true,
            binaryMessage: GCS_CANNOT_PREVIEW_MESSAGE,
          };
          return;
        }

        const contentLengthHeader = res.headers.get('content-length');
        const contentLength =
          contentLengthHeader !== null ? parseInt(contentLengthHeader, 10) : null;
        if (contentLength !== null && contentLength > TEXT_PREVIEW_MAX_BYTES) {
          controller.abort();
          this.loadState = {
            status: 'ready',
            isImage: false,
            isMarkdown: false,
            isBinary: true,
            binaryMessage: GCS_TOO_LARGE_INLINE_MESSAGE,
          };
          return;
        }

        const content = await res.text();
        if (gen !== this.generation) return;
        // A missing or unparsable Content-Length cannot be checked ahead of
        // the read, so the decoded text is held to the same limit, measured
        // in UTF-16 code units rather than bytes.
        if (content.length > TEXT_PREVIEW_MAX_BYTES) {
          this.loadState = {
            status: 'ready',
            isImage: false,
            isMarkdown: false,
            isBinary: true,
            binaryMessage: GCS_TOO_LARGE_INLINE_MESSAGE,
          };
          return;
        }
        this.loadState = { status: 'ready', isImage: false, isMarkdown, isBinary: false, content };
        return;
      }

      let content: string;
      let size: number;
      if (target.kind === 'attachment') {
        content = await res.text();
        size = target.size ?? content.length;
      } else {
        const data = (await res.json()) as { content: string; size: number };
        content = data.content;
        size = data.size;
      }
      if (gen !== this.generation) return;

      if (size > TEXT_PREVIEW_MAX_BYTES) {
        this.loadState = { status: 'ready', isImage, isMarkdown, isBinary: true };
        return;
      }
      this.loadState = { status: 'ready', isImage, isMarkdown, isBinary: false, content };
    } catch (err) {
      if (gen !== this.generation) return; // superseded — never publish a stale error
      if (err instanceof DOMException && err.name === 'AbortError') return; // intentional cancel
      this.loadState = {
        status: 'error',
        isImage,
        isMarkdown,
        isBinary: false,
        error: err instanceof Error ? err.message : 'Could not reach the server.',
      };
    }
  }

  /**
   * Loads an artifact target: its metadata (the pinned version's, or the
   * current one's), then the entry file through the hub's streaming route.
   * Every request is made under the viewer's own session, so what shows is
   * exactly what the artifact page would show them; a 403 or 404 is the
   * same "unavailable" state either way.
   */
  private async loadArtifact(target: ArtifactPreviewTarget, gen: number): Promise<void> {
    const base: LoadState = {
      status: 'loading',
      isImage: false,
      isMarkdown: false,
      isBinary: false,
    };
    this.loadState = base;
    const controller = new AbortController();
    this.controller = controller;
    const id = encodeURIComponent(target.id);
    const metaUrl =
      target.seq > 0 ? `/api/v1/artifacts/${id}/versions/${target.seq}` : `/api/v1/artifacts/${id}`;
    try {
      const res = await apiFetch(metaUrl, { signal: controller.signal });
      if (gen !== this.generation) return;
      if (res.status === 403 || res.status === 404) {
        this.loadState = {
          ...base,
          status: 'error',
          error: ARTIFACT_UNAVAILABLE_MESSAGE,
          unavailable: true,
        };
        return;
      }
      if (!res.ok) {
        this.loadState = {
          ...base,
          status: 'error',
          error: await extractApiError(res, `Failed to load artifact (HTTP ${res.status})`),
        };
        return;
      }
      const data = (await res.json()) as ArtifactResponse;
      if (gen !== this.generation) return;
      const version = data.version;
      const requestedPath = target.filePath;
      const entry = requestedPath
        ? version?.files.find((f) => !isRemoteFile(f) && f.path === requestedPath)
        : version?.files.find((f) => f.path === version.entryPath);
      if (!version || !entry) {
        this.loadState = {
          ...base,
          status: 'error',
          error: ARTIFACT_UNAVAILABLE_MESSAGE,
          unavailable: true,
        };
        return;
      }
      const artifact: ArtifactInfo = {
        title: requestedPath ? baseName(entry.path) : data.artifact.title,
        version: version.seq,
        entry: entry.path,
        pageUrl: artifactPagePath(data.artifact, target.seq),
        current: version.seq === data.artifact.currentSeq,
        ownerKind: data.artifact.ownerKind,
        ownerRef: data.artifact.ownerRef,
        homeProject: data.artifact.scopeRef,
        homeProjectId:
          data.artifact.scopeKind === 'project' && !data.scopeDeleted ? data.artifact.scopeRef : '',
        ...(requestedPath
          ? {
              fileMode: {
                rawUrl: artifactFileUrl(data.artifact.id, version.seq, entry.path),
                streamUrl: artifactFileUrl(data.artifact.id, version.seq, entry.path, true),
                mediaType: entry.mediaType,
                downloadUrl: artifactDownloadUrl(data.artifact.id, version.seq, entry.path),
                downloadName: baseName(entry.path),
                inline: isInlineType(entry.mediaType),
              },
            }
          : {}),
      };
      const renderer = rendererFor(entry.mediaType);
      if (renderer === 'html') {
        if (entry.path === version.entryPath) {
          const isAppBundle =
            isFeatureEnabled(ARTIFACTS_APPS_FLAG) &&
            version.files.some((f) => !isRemoteFile(f) && f.path === 'scion-app.json');
          const app: StandaloneArtifactAppContext | undefined = isAppBundle
            ? {
                artifactId: data.artifact.id,
                seq: version.seq,
                isCurrentVersion: version.seq === data.artifact.currentSeq,
                viewerId: this.currentUserId,
                allowedFiles: version.files
                  .filter((x) => !isRemoteFile(x) && x.mediaType.toLowerCase() === 'text/html')
                  .map((x) => x.path),
              }
            : undefined;
          await this.loadArtifactView(
            data.artifact.id,
            version.seq,
            artifact,
            base,
            gen,
            controller,
            app
          );
        } else {
          this.loadState = {
            ...base,
            status: 'ready',
            isBinary: true,
            binaryMessage: GENERIC_CANNOT_PREVIEW_MESSAGE,
            artifact,
          };
        }
        return;
      }
      if (
        renderer === 'download' ||
        (renderer !== 'image' && entry.size > TEXT_PREVIEW_MAX_BYTES)
      ) {
        this.loadState = {
          ...base,
          status: 'ready',
          isBinary: true,
          binaryMessage: requestedPath
            ? GENERIC_CANNOT_PREVIEW_MESSAGE
            : ARTIFACT_NOT_PREVIEWABLE_MESSAGE,
          artifact,
        };
        return;
      }
      const fileUrl = artifactFileUrl(data.artifact.id, version.seq, entry.path, true);
      const fileRes = await apiFetch(fileUrl, { signal: controller.signal });
      if (gen !== this.generation) return;
      if (!fileRes.ok) {
        // Unavailable looks the same on every path: no title, version or entry.
        const unavailable = fileRes.status === 403 || fileRes.status === 404;
        this.loadState = unavailable
          ? { ...base, status: 'error', error: ARTIFACT_UNAVAILABLE_MESSAGE, unavailable: true }
          : {
              ...base,
              status: 'error',
              error: await extractApiError(
                fileRes,
                `Failed to load artifact (HTTP ${fileRes.status})`
              ),
              artifact,
            };
        return;
      }
      if (renderer === 'image') {
        const blob = await fileRes.blob();
        if (gen !== this.generation) return;
        this.loadState = {
          ...base,
          status: 'ready',
          isImage: true,
          objectUrl: URL.createObjectURL(blob),
          artifact,
        };
        return;
      }
      const content = await fileRes.text();
      if (gen !== this.generation) return;
      // Markdown renders only in the artifact viewer's sandboxed frame: see markdown.
      this.loadState = {
        ...base,
        status: 'ready',
        content,
        artifact:
          renderer === 'markdown'
            ? {
                ...artifact,
                markdown: { id: data.artifact.id, seq: version.seq, files: version.files },
              }
            : artifact,
      };
    } catch {
      if (gen !== this.generation || controller.signal.aborted) return;
      this.loadState = { ...base, status: 'error', error: 'Failed to load artifact.' };
    }
  }

  /**
   * Loads an HTML entry the way the artifact page does: mints a view for
   * the version under the viewer's own session and shows its URL in the
   * sandboxed frame. The entry's bytes are not fetched, and the text size
   * cap does not apply (the page renders any size). A refused or missing
   * version is the same "unavailable" state as every other path.
   */
  private async loadArtifactView(
    artifactId: string,
    seq: number,
    artifact: ArtifactInfo,
    base: LoadState,
    gen: number,
    controller: AbortController,
    app?: StandaloneArtifactAppContext
  ): Promise<void> {
    const viewUrl = `/api/v1/artifacts/${encodeURIComponent(artifactId)}/versions/${seq}/view`;
    const res = await apiFetch(viewUrl, { method: 'POST', signal: controller.signal });
    if (gen !== this.generation) return;
    if (res.status === 403 || res.status === 404) {
      this.clearViewTimer();
      this.viewExpired = false;
      this.loadState = {
        ...base,
        status: 'error',
        error: ARTIFACT_UNAVAILABLE_MESSAGE,
        unavailable: true,
      };
      return;
    }
    if (!res.ok) {
      this.clearViewTimer();
      this.viewExpired = false;
      this.loadState = {
        ...base,
        status: 'error',
        error: await extractApiError(res, `Could not open the view (HTTP ${res.status})`),
        artifact,
      };
      return;
    }
    const view = (await res.json()) as ViewResponse;
    if (gen !== this.generation) return;
    this.loadState = {
      ...base,
      status: 'ready',
      artifact: {
        ...artifact,
        htmlView: {
          id: artifactId,
          seq,
          url: view.url,
          ...(view.viewUrl ? { viewUrl: view.viewUrl } : {}),
          expiresAt: view.expiresAt,
          remoteImages: view.remoteImages === true,
          ...(app ? { app } : {}),
        },
      },
    };
    this.scheduleViewExpiry(view.expiresAt, gen);
  }

  /**
   * Mints a fresh view for the open HTML artifact without re-fetching metadata
   * or closing the dialog, mirroring the artifact page's Reload view action.
   */
  private async reloadArtifactView(): Promise<void> {
    const artifact = this.loadState.artifact;
    const htmlView = artifact?.htmlView;
    if (!artifact || !htmlView) return;
    this.controller?.abort();
    this.clearViewTimer();
    const gen = ++this.generation;
    const controller = new AbortController();
    this.controller = controller;
    this.reloadingView = true;
    const { htmlView: _prevView, ...artifactWithoutView } = artifact;
    const base: LoadState = {
      status: 'loading',
      isImage: false,
      isMarkdown: false,
      isBinary: false,
    };
    try {
      await this.loadArtifactView(
        htmlView.id,
        htmlView.seq,
        artifactWithoutView,
        base,
        gen,
        controller,
        htmlView.app
      );
    } catch {
      if (gen !== this.generation || controller.signal.aborted) return;
      this.viewExpired = false;
      this.loadState = {
        ...base,
        status: 'error',
        error: 'Could not open the view.',
        artifact: artifactWithoutView,
      };
    } finally {
      if (gen === this.generation) {
        this.reloadingView = false;
      }
    }
  }

  private onHtmlFrameLoad = (e: Event): void => {
    const iframe = e.target as HTMLIFrameElement | null;
    if (!iframe) return;
    const app = this.loadState.artifact?.htmlView?.app;
    if (app && !this.viewExpired && isFeatureEnabled(ARTIFACTS_APPS_FLAG)) {
      void this.mountArtifactApp(iframe, app);
      return;
    }
    this.teardownArtifactApp('non_app_frame');
  };

  private async mountArtifactApp(
    iframe: HTMLIFrameElement,
    app: StandaloneArtifactAppContext
  ): Promise<void> {
    const gen = ++this.appMountGen;
    if (!app.artifactId) return;
    const loaded = await loadArtifactAppModule();
    if (gen !== this.appMountGen || !this.isConnected || this.viewExpired) return;
    const currentApp = this.loadState.artifact?.htmlView?.app;
    if (!currentApp || currentApp.artifactId !== app.artifactId || currentApp.seq !== app.seq) {
      return;
    }
    if (!this.appController) {
      this.appController = loaded.createController((snap) => {
        this.appState = snap;
      });
    }
    await this.appController.mount(iframe, {
      artifactId: app.artifactId,
      seq: app.seq,
      isCurrentVersion: app.isCurrentVersion,
      viewerId: app.viewerId ?? '',
      allowedFiles: app.allowedFiles,
      themeChoice: app.themeChoice,
      reviewBridge: null,
      reviewEnabled: false,
    });
  }

  private teardownArtifactApp(reason: string): void {
    this.appMountGen++;
    if (this.appController) {
      this.appController.invalidate(reason);
    }
    this.appState = null;
  }

  private getAppFocusReturnTarget(): HTMLElement | null {
    return (
      (this.shadowRoot?.querySelector('.app-mode-toggle') as HTMLElement | null) ??
      (this.shadowRoot?.querySelector('.file-preview-dialog') as HTMLElement | null)
    );
  }

  private onToggleAppPanel = (): void => {
    if (!this.appController || !this.appState) return;
    if (this.appState.panelOpen) {
      this.appController.closePanel();
    } else {
      this.appController.openPanel();
      void this.updateComplete.then(async () => {
        const panel = this.shadowRoot?.querySelector('scion-app-panel') as
          | (HTMLElement & { updateComplete?: Promise<unknown> })
          | null;
        if (!panel) return;
        if (panel.updateComplete) {
          await panel.updateComplete;
        }
        if (panel.isConnected && typeof panel.scrollIntoView === 'function') {
          panel.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
        }
      });
    }
  };

  private onAppPanelClose = (): void => {
    this.appController?.closePanel();
    void this.updateComplete.then(() => {
      this.getAppFocusReturnTarget()?.focus();
    });
  };

  private renderAppModeControl(seq: number) {
    const app = this.appState;
    if (!app || (!app.appVersionDetected && !app.bridgeTimedOut && !app.diagnostic)) {
      return nothing;
    }
    let modeState = 'use';
    let modeClass = 'mode-use';
    let label = 'App panel';
    if (app.bridgeTimedOut || app.diagnostic) {
      modeState = 'unavailable';
      modeClass = 'mode-unavailable';
      label = 'App panel · Unavailable';
    } else if (!app.isCurrentVersion) {
      modeState = 'history-only';
      modeClass = 'mode-unavailable';
      label = `App panel · History (v${seq})`;
    } else if (!app.appEnabled) {
      modeState = 'unavailable';
      modeClass = 'mode-unavailable';
      label = 'App panel';
    }
    const title = app.panelOpen ? 'Hide Scion app panel' : 'Show Scion app panel';
    const compactFeedback = describeCompactAppFeedback(app);
    return html`<span class="app-toolbar-controls" data-app-toolbar-controls>
      <button
        type="button"
        class="app-mode-toggle ${modeClass}"
        aria-expanded=${app.panelOpen ? 'true' : 'false'}
        title=${title}
        data-app-mode-indicator=${modeState}
        @click=${this.onToggleAppPanel}
      >
        <sl-icon name="sliders"></sl-icon>
        <span>${label}</span>
        <sl-icon name=${app.panelOpen ? 'chevron-up' : 'chevron-down'}></sl-icon>
      </button>
      ${app.autoConfirm && app.appEnabled && app.isCurrentVersion
        ? html`<button
            type="button"
            class="app-confirm-off-btn"
            title="Confirmation is off. Click to turn confirmation on."
            aria-label="Confirm: Off — turn confirmation on"
            data-app-toolbar-confirm-off
            @click=${this.onRestoreConfirmOn}
          >
            <sl-icon name="shield-exclamation"></sl-icon>
            <span>Confirm: Off</span>
          </button>`
        : nothing}
      ${compactFeedback
        ? html`<span
            class="app-compact-status ${compactFeedback.variant}"
            role=${compactFeedback.variant === 'error' ? 'alert' : 'status'}
            aria-live="polite"
            title=${compactFeedback.detail}
            data-app-compact-status
            data-status-kind=${compactFeedback.variant}
          >
            <sl-icon name=${compactFeedback.icon}></sl-icon>
            <span class="app-compact-status-text">${compactFeedback.label}</span>
          </span>`
        : nothing}
      ${compactFeedback?.actionKind === 'reconnect' && compactFeedback.actionLabel
        ? html`<button
            type="button"
            class="app-reconnect-btn"
            title=${compactFeedback.detail}
            aria-label=${`${compactFeedback.actionLabel} app session`}
            data-app-toolbar-reconnect
            ?disabled=${app.sessionRecovering}
            @click=${this.onReconnectAppSession}
          >
            <sl-icon name="arrow-clockwise"></sl-icon>
            <span>${compactFeedback.actionLabel}</span>
          </button>`
        : nothing}
    </span>`;
  }

  private onRestoreConfirmOn = (): void => {
    this.appController?.setAutoConfirm(false);
  };

  private onReconnectAppSession = (): void => {
    void this.appController?.refreshBinding();
  };

  /**
   * An HTML entry: the untrusted view frame the artifact page renders
   * (renderUntrustedViewFrame), under the same remote-images and expiry notices.
   */
  private renderArtifactHtml(info: ArtifactInfo, view: NonNullable<ArtifactInfo['htmlView']>) {
    const owner = principalLabel(
      info.ownerKind,
      info.ownerRef,
      this.artifactNames.owner,
      this.currentUserId
    );
    return html`
      ${view.remoteImages
        ? html`<sl-alert class="notice" variant="warning" open>
            <sl-icon slot="icon" name="exclamation-triangle"></sl-icon>
            Remote images are not loaded in HTML artifacts; include them in the bundle.
          </sl-alert>`
        : nothing}
      ${this.viewExpired
        ? html`<sl-alert class="notice expired" variant="neutral" open>
            <sl-icon slot="icon" name="clock-history"></sl-icon>
            This view has expired.
            <sl-button
              size="small"
              ?loading=${this.reloadingView}
              @click=${(): void => void this.reloadArtifactView()}
              >Reload view</sl-button
            >
          </sl-alert>`
        : nothing}
      ${renderUntrustedViewFrame({
        url: view.url,
        title: info.title,
        owner,
        onLoad: this.onHtmlFrameLoad,
      })}
      ${view.app && this.appState?.panelOpen
        ? html`<div class="preview-app-panel">
            <scion-app-panel
              .artifactId=${view.app.artifactId}
              .viewedSeq=${view.app.seq}
              .isCurrentVersion=${view.app.isCurrentVersion}
              .ownerDisplayName=${this.appState.ownerDisplayName}
              .ownerAvailability=${this.appState.ownerAvailability}
              .actions=${this.appState.actions}
              .appEnabled=${this.appState.appEnabled}
              .bridgeReady=${this.appState.bridgeReady}
              .bridgeTimedOut=${this.appState.bridgeTimedOut}
              .appSupported=${this.appState.appSupported}
              .diagnostic=${this.appState.diagnostic}
              .bindingExpired=${this.appState.bindingExpired}
              .sessionRecovering=${this.appState.sessionRecovering}
              .sessionRecoveryError=${this.appState.sessionRecoveryError}
              .activeRequest=${this.appState.activeRequest}
              .polling=${this.appState.polling}
              .statusError=${this.appState.statusError}
              .stateDeclared=${this.appState.stateDeclared}
              .autoConfirm=${this.appState.autoConfirm}
              .autoConfirmPausedReason=${this.appState.autoConfirmPausedReason}
              @app-panel-close=${this.onAppPanelClose}
              @app-panel-retry=${(): void => void this.appController?.refreshActiveRequestStatus()}
              @app-panel-refresh-session=${(): void => void this.appController?.refreshBinding()}
              @app-panel-autoconfirm-change=${(e: CustomEvent<{ enabled: boolean }>): void =>
                this.appController?.setAutoConfirm(Boolean(e.detail?.enabled))}
            ></scion-app-panel>
          </div>`
        : nothing}
    `;
  }

  /**
   * Looks up the owner's and home project's display names the way the
   * artifact page does (client/principal-names.ts): each is the viewer's
   * own read of that principal or project, so a name the viewer may not
   * see stays unknown (the owner shows as a short id, the project not at
   * all).
   */
  private loadArtifactNames(info: ArtifactInfo, gen: number): void {
    this.artifactNames = { owner: '', project: '' };
    // The signed-in user is shown as "You"; no lookup is needed.
    if (!(info.ownerKind === 'user' && info.ownerRef === this.currentUserId)) {
      void principalName(info.ownerKind, info.ownerRef).then((owner) => {
        if (gen === this.generation && owner) this.artifactNames = { ...this.artifactNames, owner };
      });
    }
    void projectName(info.homeProject).then((project) => {
      if (gen === this.generation && project) {
        this.artifactNames = { ...this.artifactNames, project };
      }
    });
  }

  /** Footer text: entry path, owner and home project, as far as known. */
  private artifactFooterText(info: ArtifactInfo): string {
    const parts = [info.entry];
    if (info.ownerRef) {
      parts.push(
        `owner ${principalLabel(info.ownerKind, info.ownerRef, this.artifactNames.owner, this.currentUserId)}`
      );
    }
    if (this.artifactNames.project) parts.push(this.artifactNames.project);
    return parts.join(' · ');
  }

  /** Copies the artifact's reference (scion://artifact/<id>[@<seq>]). */
  private async copyArtifactRef(target: ArtifactPreviewTarget): Promise<void> {
    await this.copyText(formatArtifactRef(target.id, target.seq));
  }

  /** Copies the attachment's reference (scion://attachment/<id>). */
  private async copyAttachmentRef(target: AttachmentPreviewTarget): Promise<void> {
    await this.copyText(formatAttachmentRef(target.id));
  }

  /** Requests the parent to open the Save as artifact dialog for this attachment. */
  private requestSaveAsArtifact(target: AttachmentPreviewTarget): void {
    if (!this.allowSaveAsArtifact || !this.canPublishArtifacts) return;
    this.dispatchEvent(
      new CustomEvent('save-attachment-as-artifact', {
        detail: {
          attachment: {
            id: target.id,
            name: this.displayNameFor(target),
            mime: this.loadState.resolvedMime ?? target.mime ?? 'application/octet-stream',
            size: this.loadState.resolvedSize ?? target.size ?? 0,
          },
        },
        bubbles: true,
        composed: true,
      })
    );
    this.close();
  }

  private displayNameFor(target: PreviewTarget): string {
    if (target.kind === 'attachment') {
      return this.loadState.resolvedName || target.name || `attachment-${target.id.slice(0, 8)}`;
    }
    return target.name;
  }

  private handleNestedPreviewOpen(detail: ArtifactPreviewOpenDetail): void {
    let nextTarget: PreviewTarget;
    if (detail.kind === 'attachment') {
      nextTarget = { kind: 'attachment', id: detail.id };
    } else {
      const projectId = this.loadState.artifact?.homeProjectId ?? '';
      if (!projectId) return;
      nextTarget = {
        kind: 'path',
        projectId,
        containerPath: detail.containerPath,
        location: detail.location,
        name: detail.name,
      };
    }
    const ev = new CustomEvent<{ target: PreviewTarget }>('artifact-link-preview', {
      detail: { target: nextTarget },
      bubbles: true,
      composed: true,
      cancelable: true,
    });
    if (this.dispatchEvent(ev)) {
      this.target = nextTarget;
    }
  }

  private retry(): void {
    void this.load();
  }

  /**
   * An image that downloaded but will not decode (corrupt bytes, or a type
   * the browser can't render) would otherwise show the browser's
   * broken-image icon. Switch to the same error state as a fetch failure,
   * so Retry stays available. The handler is bound to the object URL it was
   * rendered with: a late event for a URL that is no longer current (the
   * target changed, or a retry already replaced it) is ignored. Revoking
   * here and dropping `objectUrl` from the state means a later disconnect
   * or retry has nothing left to revoke, so the URL is revoked exactly once.
   */
  private onImageError(objectUrl: string | undefined): void {
    const state = this.loadState;
    if (!objectUrl || state.status !== 'ready' || state.objectUrl !== objectUrl) return;
    this.revokeObjectUrl();
    this.loadState = {
      status: 'error',
      isImage: true,
      isMarkdown: false,
      isBinary: false,
      error: "This image couldn't be displayed.",
    };
  }

  private close(): void {
    this.dispatchEvent(
      new CustomEvent('chat-file-preview-close', { bubbles: true, composed: true })
    );
  }

  private toggleSource(): void {
    this.showSource = !this.showSource;
  }

  private async copyContent(): Promise<void> {
    const text = this.loadState.content;
    if (text === undefined) return;
    await this.copyText(text);
  }

  /**
   * Copies `text`, then shows the brief "copied" state, or the failure toast
   * when the clipboard is unavailable (an insecure context) or denies the write.
   */
  private async copyText(text: string): Promise<void> {
    if (!(await copyToClipboard(text))) {
      showCopyFailedToast();
      return;
    }
    this.copied = true;
    this.clearCopyTimer();
    this.copyTimer = setTimeout(() => {
      this.copied = false;
      this.copyTimer = null;
    }, 1500);
  }

  private renderBody() {
    const target = this.target;
    const state = this.loadState;
    if (!target) return nothing;

    if (state.status === 'loading') {
      return html`
        <div class="file-preview-placeholder">
          <sl-spinner></sl-spinner>
          Loading file…
        </div>
      `;
    }
    if (state.status === 'error') {
      // The `target.kind === 'gcs'` half is redundant with `state.showConsoleLink`
      // alone: that field is only ever set inside load()'s gcs branch, so it
      // stays undefined (falsy) for every path/attachment error. Kept because
      // buildCloudConsoleUrl below is only valid to call on a GcsPreviewTarget,
      // so TypeScript needs the narrowing either way.
      return html`
        <div class="file-preview-placeholder error">
          <p>${state.error}</p>
          ${target.kind === 'gcs' && state.showConsoleLink
            ? html`<a
                class="console-fallback-link"
                href=${buildCloudConsoleUrl(target.bucket, target.object)}
                target="_blank"
                rel="noopener noreferrer"
              >
                Open in Cloud Console
              </a>`
            : nothing}
          ${state.unavailable
            ? nothing
            : html`<sl-button size="small" @click=${() => this.retry()}>
                <sl-icon slot="prefix" name="arrow-clockwise"></sl-icon>
                Retry
              </sl-button>`}
        </div>
      `;
    }
    if (state.isImage) {
      return html`<img
        class="file-preview-image"
        src=${state.objectUrl ?? ''}
        alt=${this.displayNameFor(target)}
        @error=${(): void => this.onImageError(state.objectUrl)}
      />`;
    }
    if (state.isBinary) {
      return html`
        <div class="file-preview-placeholder">
          ${state.binaryMessage ?? GENERIC_CANNOT_PREVIEW_MESSAGE}
        </div>
      `;
    }
    if (state.isMarkdown && !this.showSource) {
      return html`<scion-markdown-preview
        .content=${state.content ?? ''}
        same-origin-images
      ></scion-markdown-preview>`;
    }
    if (state.artifact?.htmlView) {
      return this.renderArtifactHtml(state.artifact, state.artifact.htmlView);
    }
    const md = state.artifact?.markdown;
    if (md) {
      return html`<scion-artifact-markdown-frame
        .content=${state.content ?? ''}
        .artifactId=${md.id}
        .seq=${md.seq}
        .entryPath=${state.artifact?.entry ?? ''}
        .files=${md.files}
        .projectId=${state.artifact?.homeProjectId ?? ''}
        @artifact-open-preview=${(e: CustomEvent<ArtifactPreviewOpenDetail>): void => {
          this.handleNestedPreviewOpen(e.detail);
        }}
      ></scion-artifact-markdown-frame>`;
    }
    return html`
      <scion-code-editor
        .content=${state.content ?? ''}
        language=${getLanguageFromPath(state.artifact?.entry ?? this.displayNameFor(target))}
        readonly
      ></scion-code-editor>
    `;
  }

  override render() {
    const target = this.target;
    if (!target) return nothing;
    const state = this.loadState;
    // Computed inside a try, exactly like `load()`'s own call to the same
    // function: an unsafe target makes this throw rather than being
    // normalized into a guessed URL, and `render()` must never propagate
    // that. `load()` hits the identical throw and already puts `state` into
    // `'error'` with a Retry action, so the only thing this component owns
    // here is not also crashing the *rest* of this render over the Download
    // button's href — sl-dialog's own header close button and the error
    // placeholder's Retry stay available either way.
    if (target.kind === 'artifact') return this.renderArtifactDialog(target);
    let downloadUrl: string | null;
    try {
      downloadUrl = downloadUrlFor(target);
    } catch {
      downloadUrl = null;
    }
    const name = this.displayNameFor(target);
    const secondary = target.kind === 'path' ? target.containerPath : name;
    const suppressDownload =
      (state.status === 'error' && state.unavailable) ||
      (target.kind === 'attachment' && state.status === 'error') ||
      (target.kind === 'gcs' && state.status === 'error' && state.errorStatus === 413);

    return html`
      <sl-dialog
        class="file-preview-dialog"
        open
        label=${name}
        @sl-after-hide=${(e: Event) => {
          if (e.target === e.currentTarget) this.close();
        }}
      >
        ${this.renderBody()}
        <div slot="footer" class="footer">
          <span class="path" title=${secondary}>${secondary}</span>
          ${state.status === 'ready' && state.isMarkdown
            ? html`
                <sl-button size="small" @click=${() => this.toggleSource()}>
                  <sl-icon slot="prefix" name=${this.showSource ? 'eye' : 'code'}></sl-icon>
                  ${this.showSource ? 'Preview' : 'Source'}
                </sl-button>
              `
            : nothing}
          ${state.status === 'ready' && state.isMarkdown && this.showSource
            ? html`
                <sl-button size="small" @click=${() => this.copyContent()}>
                  <sl-icon slot="prefix" name=${this.copied ? 'check2' : 'clipboard'}></sl-icon>
                  ${this.copied ? 'Copied!' : 'Copy'}
                </sl-button>
              `
            : nothing}
          ${target.kind === 'attachment' && isFeatureEnabled(ATTACHMENT_ARTIFACTS_FLAG)
            ? html`
                ${this.allowSaveAsArtifact
                  ? html`
                      <sl-button
                        class="save-as-artifact-btn"
                        size="small"
                        ?disabled=${!this.canPublishArtifacts}
                        title=${this.canPublishArtifacts
                          ? 'Save as artifact'
                          : "You don't have permission to publish artifacts"}
                        @click=${() => this.requestSaveAsArtifact(target)}
                      >
                        <sl-icon slot="prefix" name="file-earmark-plus"></sl-icon>
                        Save as artifact…
                      </sl-button>
                    `
                  : nothing}
                <sl-button
                  class="copy-attachment-ref-btn"
                  size="small"
                  @click=${() => void this.copyAttachmentRef(target)}
                >
                  <sl-icon slot="prefix" name=${this.copied ? 'check2' : 'clipboard'}></sl-icon>
                  ${this.copied ? 'Copied!' : 'Copy reference'}
                </sl-button>
              `
            : nothing}
          ${downloadUrl !== null && !suppressDownload
            ? html`
                <sl-button href=${downloadUrl} download=${name} size="small">
                  <sl-icon slot="prefix" name="download"></sl-icon>
                  Download
                </sl-button>
              `
            : nothing}
        </div>
      </sl-dialog>
    `;
  }

  /**
   * The artifact dialog: same body renderers, titled with the artifact's own
   * title and version once loaded, and a footer of the entry path, Copy
   * link and Open in artifact viewer (Close instead when unavailable).
   */
  private renderArtifactDialog(target: ArtifactPreviewTarget) {
    const state = this.loadState;
    const info = state.artifact;
    const isFile = !!target.filePath;
    const label = state.unavailable
      ? isFile
        ? 'File unavailable'
        : 'Artifact unavailable'
      : (info?.title ?? target.name);
    const secondary =
      info && !state.unavailable
        ? info.fileMode
          ? info.entry
          : this.artifactFooterText(info)
        : '';
    return html`
      <sl-dialog
        class="file-preview-dialog"
        ?open=${!this.standaloneView}
        label=${label}
        @sl-after-hide=${(e: Event) => {
          if (e.target === e.currentTarget && !this.standaloneView) this.close();
        }}
      >
        <span slot="label" class="artifact-label">
          ${label}
          ${info && !state.unavailable
            ? html`<span class="version-badge"
                >v${info.version}${info.current ? ' · current' : ''}</span
              >`
            : nothing}
          ${info?.htmlView?.app && !state.unavailable
            ? this.renderAppModeControl(info.htmlView.app.seq)
            : nothing}
        </span>
        ${this.renderBody()}
        <div slot="footer" class="footer">
          <span class="path" title=${secondary}>${secondary}</span>
          ${isFile
            ? html`
                ${state.unavailable
                  ? html`<sl-button size="small" @click=${() => this.close()}>Close</sl-button>`
                  : nothing}
                ${info?.fileMode && !state.unavailable
                  ? html`
                      ${info.htmlView
                        ? this.viewExpired
                          ? nothing
                          : this.standaloneMode
                            ? html`<sl-button
                                size="small"
                                class="standalone-open-view"
                                @click=${(): void => {
                                  if (!info.htmlView) return;
                                  this.appController?.cancelPendingProposal('mode_change');
                                  const owner = principalLabel(
                                    info.ownerKind,
                                    info.ownerRef,
                                    this.artifactNames.owner,
                                    this.currentUserId
                                  );
                                  void this.openStandaloneTarget({
                                    kind: 'html',
                                    title: info.title,
                                    path: info.entry,
                                    url: info.htmlView.url,
                                    owner,
                                    ...(info.htmlView.app ? { app: info.htmlView.app } : {}),
                                  });
                                }}
                              >
                                <sl-icon slot="prefix" name="box-arrow-up-right"></sl-icon>
                                Open in full view
                              </sl-button>`
                            : html`<sl-button
                                size="small"
                                href=${newTabViewUrl(info.htmlView)}
                                target="_blank"
                                rel="noopener noreferrer"
                              >
                                <sl-icon slot="prefix" name="box-arrow-up-right"></sl-icon>
                                Open in new tab
                              </sl-button>`
                        : info.fileMode.inline
                          ? this.standaloneMode
                            ? html`<sl-button
                                size="small"
                                class="standalone-open-raw"
                                @click=${(): void => {
                                  if (!info.fileMode) return;
                                  void this.openStandaloneTarget({
                                    kind: 'raw',
                                    title: info.title,
                                    path: info.entry,
                                    rawUrl: info.fileMode.rawUrl,
                                    streamUrl: info.fileMode.streamUrl,
                                    mediaType: info.fileMode.mediaType,
                                  });
                                }}
                              >
                                <sl-icon slot="prefix" name="box-arrow-up-right"></sl-icon>
                                Open raw
                              </sl-button>`
                            : html`<sl-button
                                size="small"
                                href=${info.fileMode.rawUrl}
                                target="_blank"
                                rel="noopener noreferrer"
                              >
                                <sl-icon slot="prefix" name="box-arrow-up-right"></sl-icon>
                                Open raw
                              </sl-button>`
                          : nothing}
                      <sl-button
                        size="small"
                        href=${info.fileMode.downloadUrl}
                        download=${info.fileMode.downloadName}
                      >
                        <sl-icon slot="prefix" name="download"></sl-icon>
                        Download
                      </sl-button>
                    `
                  : nothing}
              `
            : html`
                <sl-button size="small" @click=${() => this.copyArtifactRef(target)}>
                  <sl-icon slot="prefix" name=${this.copied ? 'check2' : 'clipboard'}></sl-icon>
                  ${this.copied ? 'Copied!' : 'Copy link'}
                </sl-button>
                ${state.unavailable
                  ? html`<sl-button size="small" @click=${() => this.close()}>Close</sl-button>`
                  : nothing}
                ${info && !state.unavailable
                  ? html`
                      <sl-button size="small" variant="primary" href=${info.pageUrl}>
                        <sl-icon slot="prefix" name="box-arrow-up-right"></sl-icon>
                        Open in artifact viewer
                      </sl-button>
                    `
                  : nothing}
              `}
        </div>
      </sl-dialog>
      ${this.appState?.pendingProposal
        ? html`<scion-app-confirm-dialog
            ?open=${true}
            .proposal=${this.appState.pendingProposal}
            .submitting=${this.appState.submitting}
            .unavailableRetry=${this.appState.unavailableRetry}
            .errorMessage=${this.appState.dialogError}
            .returnFocusTo=${this.getAppFocusReturnTarget()}
            @app-confirm-submit=${(): void => void this.appController?.confirmProposal()}
            @app-confirm-retry=${(): void => void this.appController?.manualRetryProposal()}
            @app-confirm-cancel=${(): void =>
              this.appController?.cancelPendingProposal('user_declined')}
          ></scion-app-confirm-dialog>`
        : nothing}
      <scion-artifact-standalone-view
        .target=${this.standaloneView}
        @artifact-open-preview=${(e: CustomEvent<ArtifactPreviewOpenDetail>): void => {
          this.standaloneOpenGen++;
          this.standaloneView = null;
          this.handleNestedPreviewOpen(e.detail);
        }}
        @standalone-view-close=${(): void => {
          this.standaloneOpenGen++;
          this.standaloneView = null;
        }}
      ></scion-artifact-standalone-view>
    `;
  }

  private async openStandaloneTarget(target: StandaloneArtifactViewTarget): Promise<void> {
    const gen = this.generation;
    const openGen = ++this.standaloneOpenGen;
    try {
      await import('../artifact-standalone-view.js');
    } catch {
      return;
    }
    if (gen !== this.generation || openGen !== this.standaloneOpenGen) return;
    this.standaloneView = target;
  }

  static override styles = [
    untrustedViewFrameStyles,
    css`
      :host {
        display: contents;
      }
      /* One dialog serves both a path preview (code/markdown panel) and an
     * attachment preview (full-height image), so its width policy must be
     * generous enough for either content type. */
      .file-preview-dialog::part(panel) {
        width: min(90vw, 900px);
        /* The app frame's height, not the viewport's: it shrinks with the
         iOS keyboard and the browser toolbar (see client/viewport.ts). */
        max-height: calc(var(--scion-app-height, 100dvh) * 0.85);
      }
      .file-preview-dialog::part(body) {
        padding: 0;
        overflow: auto;
      }
      .file-preview-placeholder {
        padding: 2rem;
        text-align: center;
        color: var(--scion-text-muted, #64748b);
        display: flex;
        flex-direction: column;
        align-items: center;
        gap: 0.75rem;
      }
      .file-preview-placeholder.error {
        color: var(--sl-color-danger-600, #dc2626);
      }
      .console-fallback-link {
        color: var(--sl-color-primary-600, #2563eb);
        font-size: var(--chat-fs-base, 0.875rem);
      }
      .file-preview-image {
        display: block;
        margin: 0 auto;
        max-width: 100%;
        max-height: calc(var(--scion-app-height, 100dvh) * 0.75);
        object-fit: contain;
      }
      .notice {
        margin: 0.5rem;
      }
      .untrusted {
        --untrusted-frame-height: calc(var(--scion-app-height, 100dvh) * 0.65);
      }
      .artifact-label {
        display: inline-flex;
        align-items: center;
        flex-wrap: wrap;
        gap: 0.4rem 0.5rem;
        min-width: 0;
        max-width: 100%;
      }
      .version-badge {
        font-size: 0.6875rem;
        font-weight: 500;
        padding: 0.0625rem 0.5rem;
        border: 1px solid var(--scion-border, #e2e8f0);
        border-radius: 999px;
        background: var(--scion-bg-subtle, #f1f5f9);
        color: var(--scion-text-muted, #475569);
      }
      .footer {
        display: flex;
        gap: 0.5rem;
        align-items: center;
        width: 100%;
      }
      .footer .path {
        flex: 1;
        font-size: var(--chat-fs-base, 0.875rem);
        color: var(--scion-text-muted, #64748b);
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
      }
      .app-mode-toggle {
        display: inline-flex;
        align-items: center;
        gap: 0.3rem;
        font: inherit;
        font-size: 0.75rem;
        font-weight: 500;
        padding: 0.2rem 0.5rem;
        border-radius: var(--scion-radius-sm);
        border: 1px solid var(--scion-border);
        background: var(--scion-surface);
        color: var(--scion-text);
        cursor: pointer;
        line-height: 1.25;
      }
      .app-mode-toggle:hover {
        border-color: var(--scion-border-hover);
        background: var(--scion-action-hover-primary-bg);
      }
      .app-mode-toggle:focus-visible {
        outline: 2px solid var(--scion-primary);
        outline-offset: 2px;
      }
      .app-mode-toggle.mode-unavailable {
        border-color: var(--scion-border);
        color: var(--scion-text-muted);
      }
      .app-mode-toggle[aria-expanded='true'] {
        border-color: var(--scion-primary);
        background: var(--scion-primary);
        color: var(--scion-primary-text);
      }
      .app-mode-toggle[aria-expanded='true']:hover {
        border-color: var(--scion-primary-hover);
        background: var(--scion-primary-hover);
      }
      .app-toolbar-controls {
        display: inline-flex;
        align-items: center;
        flex-wrap: wrap;
        gap: 0.35rem;
        min-width: 0;
        max-width: 100%;
      }
      .app-confirm-off-btn {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
        font: inherit;
        font-size: 0.75rem;
        font-weight: 600;
        padding: 0.25rem 0.5rem;
        border-radius: var(--scion-radius-sm);
        border: 1px solid var(--scion-warning-border);
        background: var(--scion-warning-bg);
        color: var(--scion-warning-text);
        cursor: pointer;
        line-height: 1.25;
        white-space: nowrap;
        flex-shrink: 0;
      }
      .app-confirm-off-btn:hover {
        background: var(--scion-action-hover-warning-bg);
        border-color: var(--scion-warning-border);
      }
      .app-confirm-off-btn:focus-visible {
        outline: 2px solid var(--scion-primary);
        outline-offset: 2px;
      }
      .app-reconnect-btn {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
        font: inherit;
        font-size: 0.75rem;
        font-weight: 600;
        padding: 0.25rem 0.5rem;
        border-radius: var(--scion-radius-sm);
        border: 1px solid var(--scion-warning-border);
        background: var(--scion-warning-bg);
        color: var(--scion-warning-text);
        cursor: pointer;
        line-height: 1.25;
        white-space: nowrap;
        flex-shrink: 0;
      }
      .app-reconnect-btn:hover {
        background: var(--scion-action-hover-warning-bg);
        border-color: var(--scion-warning-border);
      }
      .app-reconnect-btn:focus-visible {
        outline: 2px solid var(--scion-primary);
        outline-offset: 2px;
      }
      .app-reconnect-btn:disabled {
        opacity: 0.6;
        cursor: not-allowed;
      }
      .app-compact-status {
        display: inline-flex;
        align-items: center;
        gap: 0.25rem;
        min-width: 0;
        max-width: min(14rem, 100%);
        padding: 0.2rem 0.5rem;
        border-radius: var(--scion-radius-full);
        border: 1px solid var(--scion-border);
        background: var(--scion-surface);
        color: var(--scion-text-muted);
        font-size: 0.75rem;
        font-weight: 500;
        line-height: 1.25;
      }
      .app-compact-status > sl-icon {
        flex-shrink: 0;
      }
      .app-compact-status-text {
        min-width: 0;
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
      }
      .app-compact-status.progress {
        border-color: var(--scion-primary);
        background: var(--scion-primary-tint);
        color: var(--scion-primary);
      }
      .app-compact-status.success {
        border-color: var(--scion-success-border);
        background: var(--scion-success-bg);
        color: var(--scion-success-text);
      }
      .app-compact-status.error {
        border-color: var(--scion-warning-border);
        background: var(--scion-warning-bg);
        color: var(--scion-warning-text);
      }
      .preview-app-panel {
        padding: 0 0.75rem 0.75rem;
      }
    `,
  ];
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-chat-file-preview': ScionChatFilePreview;
  }
}
