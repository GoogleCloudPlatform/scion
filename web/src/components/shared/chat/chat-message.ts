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
 * Chat message bubble component.
 *
 * Renders one message in the chat thread. Handles:
 * - User messages right-aligned, agent messages left-aligned
 * - Agent avatar (colour + initials hashed from slug)
 * - Markdown content via the shared utility
 * - Code blocks: monospace, horizontal scroll, copy button (no syntax highlighting)
 * - Attachments: chip showing basename, full path on hover, NOT clickable
 * - Text/code attachments: a short read-only preview slice with expand + download
 * - Image attachments: an inline thumbnail with a hover expand + download toolbar
 * - Artifact references: chips (title · vN · owner, or "Artifact unavailable")
 *   and linkified scion://artifact/ URLs, both opening an in-place preview
 * - Badges: urgent, broadcasted, channel provenance
 */

import { LitElement, html, css, nothing } from 'lit';
import type { TemplateResult } from 'lit';
import { customElement, property, state } from 'lit/decorators.js';
import { styleMap } from 'lit/directives/style-map.js';
import { apiFetch } from '../../../client/api.js';
import { peekUser, resolveUser, userDisplayName } from '../../../client/user-directory.js';
import { getMarkdownRenderer } from '../../../utils/markdown.js';
import { formatInstant, formatInstantWithZone } from '../../../utils/time.js';
import { DisplayZoneController } from '../../../utils/display-zone-controller.js';
import { getLanguageFromPath } from '../code-editor.js';
import { hashColor, getInitials } from './chat-avatar.js';
import '../avatars/agent-avatar.js';
import { resolveRenderableAvatar } from '../avatars/resolve.js';
import type { ResolvedAgentAvatar } from '../../../shared/types.js';
import {
  CONTAINER_PATH_PATTERN,
  GITHUB_REF_REGEX,
  extensionOf,
  isContainerPathPrefix,
  isRecognizedFilePath,
  isSafeInlineRasterImage,
  isMarkdownFileName,
  formatFileSize,
  GCS_URI_PATTERN,
  buildAttachmentDownloadUrl,
  buildFileApiUrl,
  buildGcsLinkElement,
  parseGcsUri,
  parseRecognizedContainerPath,
  resolveGcsMatch,
  ARTIFACT_REF_PATTERN,
  buildArtifactLinkElement,
  parseStrictArtifactHref,
} from '../../../utils/chat-file-links.js';
import { triggerFileDownload } from '../../../utils/download-url.js';
import {
  agentSecretsEnabled,
  chatReactionsEnabled,
  codeSpanMentionsEnabled,
  commandRequestsEnabled,
  decisionsEnabled,
  FEATURE_FLAGS_CHANGED_EVENT,
  isFeatureEnabled,
} from '../../../utils/feature-flags.js';
import {
  REACTION_EMOJIS,
  formatReactionAriaLabel,
  formatReactionTooltip,
  type MessageReactions,
  type ReactionSummary,
} from '../../../client/chat-reactions.js';
import {
  ATTACHMENT_ARTIFACTS_FLAG,
  formatAttachmentRef,
  orderArtifactRefs,
  type MessageArtifactRef,
} from '../../../client/artifacts.js';
import { showToast } from '../../../utils/toast.js';
import './chat-file-preview.js';
import type { PreviewTarget } from './chat-file-preview.js';
import '../code-editor.js';
import '../markdown-preview.js';
import {
  buildAmbiguousHumanHandles,
  isMentionableHandle,
  parseCodeSpanMention,
  toMentionSlug,
  type HumanHandlePrincipal,
  type MentionRosterAgent,
} from './prose-mentions.js';
import './chat-decisions.js';
import type { DecisionArtifactOpenDetail } from './chat-decisions.js';
import './chat-decision-response.js';
import './chat-secret-request.js';
import './chat-command-request.js';
import './command-confirm-dialog.js';
import type { CommandConfirmSubmitDetail } from './command-confirm-dialog.js';
import {
  SHELL_EXECUTE_LANGS,
  evaluateMarkdownBlockExecuteState,
  markdownRunStatusLabel,
  markdownRunStatusTone,
} from './markdown-execute.js';
import { stateManager } from '../../../client/state.js';
import {
  fetchSecretRequestCard,
  type SecretRequestCardResponse,
} from '../../../client/secret-requests.js';
import {
  createCommandRequestFromMessage,
  fetchCommandRequestDetail,
  generateCommandRequestIdempotencyKey,
  mapCommandRequestConflictMessage,
  newerCommandRequestView,
  type CommandRequestDetailResponse,
  type CommandRequestExecContainerView,
  type CommandRequestRunView,
  type CommandRequestUpdatedEvent,
  type CommandRequestView,
} from '../../../client/command-requests.js';
import { ANSWERABLE } from '../../../client/decision-prompts.js';
import type { AskerAnswerability } from '../../../client/decision-prompts.js';
import type {
  DecisionAnswerMode,
  DecisionResponseSetView,
  DecisionResponseView,
  DecisionView,
} from '../../../shared/types.js';
import { copyToClipboard, showCopyFailedToast } from '../../../utils/clipboard.js';

/** Tooltip shown on a failed message whose target agent was deleted. */
export const DELETED_AGENT_TOOLTIP = 'Mention a live agent with @ to resend.';

/** Tooltip shown on a message sender name when the authoring agent was deleted. */
export const DELETED_SENDER_TOOLTIP = 'Agent deleted';

/**
 * Whether a failed message's reason/code indicates an unreachable deleted agent.
 * Matches both explicit `agent_unreachable` codes and history rows without a code.
 */
export function isDeletedUnreachableReason(
  reason: string | null | undefined,
  code?: string
): boolean {
  if (!reason) return false;
  const isUnreachable =
    code === 'agent_unreachable' || (!code && reason.startsWith('Agent unreachable'));
  return isUnreachable && reason.endsWith('(deleted)');
}

/** Label and toast text for a message that failed because the target agent was deleted. */
export function formatDeletedAgentLabel(agentSlug: string): string {
  return agentSlug
    ? `Not delivered — @${agentSlug} was deleted`
    : 'Not delivered — agent was deleted';
}

/** Structured attachment reference from the W7 API. */
export interface AttachmentRefInfo {
  id: string;
  name: string;
  mime: string;
  size: number;
  /** Pixel width of an image attachment, when the server knows it. */
  width?: number;
  /** Pixel height of an image attachment, when the server knows it. */
  height?: number;
}

/** Roster entry used to resolve `@<email>` and code-span `@<slug>` mentions (ptone/scion#8133, ptone/scion#8783). */
export interface ChatMessageMember {
  id?: string;
  name?: string;
  displayName?: string;
  email?: string;
  kind?: string;
  slug?: string;
}

/** Detail emitted when a highlighted `@mention` requests its context menu. */
export interface MentionContextMenuDetail {
  slug: string;
  mentionEl: HTMLElement;
  clientX: number;
  clientY: number;
  fromKeyboard: boolean;
  originalEvent?: MouseEvent | undefined;
}

/** Detail emitted on `pointerdown` over a highlighted `@mention` (for touch long-press). */
export interface MentionPointerDownDetail {
  slug: string;
  mentionEl: HTMLElement;
  originalEvent: PointerEvent;
}

/** How long a press-time selection snapshot stays valid for the ensuing `contextmenu`. */
const CONTEXT_PRESS_WINDOW_MS = 1000;

type ComposedSelection = Selection & {
  getComposedRanges?: (options: { shadowRoots: ShadowRoot[] }) => StaticRange[];
};

function hasRangeSelection(sel: Selection | null | undefined): sel is Selection {
  return !!sel && sel.type === 'Range';
}

function ancestorShadowRoots(node: Node): ShadowRoot[] {
  const roots: ShadowRoot[] = [];
  let cur: Node | null = node;
  while (cur) {
    const root = cur.getRootNode();
    if (root instanceof ShadowRoot) {
      roots.push(root);
      cur = root.host;
    } else {
      break;
    }
  }
  return roots;
}

function staticRangeCoversNode(sr: StaticRange, target: Node): boolean {
  if (sr.collapsed) return false;
  const startRoot = sr.startContainer.getRootNode();
  const endRoot = sr.endContainer.getRootNode();
  let node: Node | null = target;
  while (node) {
    const root = node.getRootNode();
    if (startRoot === root || endRoot === root) {
      const range = document.createRange();
      if (startRoot === root) {
        range.setStart(sr.startContainer, sr.startOffset);
      } else {
        range.setStart(root, 0);
      }
      if (endRoot === root) {
        range.setEnd(sr.endContainer, sr.endOffset);
      } else {
        range.setEnd(root, root.childNodes.length);
      }
      return !range.collapsed && range.intersectsNode(node);
    }
    if (root instanceof ShadowRoot) {
      node = root.host;
    } else {
      return false;
    }
  }
  return false;
}

function selectionRangesCoverNode(sel: Selection | null | undefined, target: Node): boolean {
  if (!hasRangeSelection(sel)) return false;
  const targetRoot = target.getRootNode();
  for (let i = 0; i < sel.rangeCount; i++) {
    const range = sel.getRangeAt(i);
    if (range.collapsed) continue;
    if (range.startContainer.getRootNode() === targetRoot && range.intersectsNode(target)) {
      return true;
    }
  }
  return false;
}

/**
 * Whether an active non-empty text selection covers or intersects `target`.
 * Uses `Selection.getComposedRanges` across `target`'s enclosing shadow roots
 * when available, falling back to `ShadowRoot.getSelection` and
 * `window.getSelection`.
 */
export function selectionCoversNode(target?: EventTarget | null): boolean {
  if (!(target instanceof Node) || typeof window === 'undefined') return false;
  const sel: ComposedSelection | null =
    typeof window.getSelection === 'function' ? window.getSelection() : null;
  if (sel && typeof sel.getComposedRanges === 'function') {
    // A collapsed Caret inside an unrelated shadow tree (for example after
    // clicking in a sibling header component) is re-targeted by
    // getComposedRanges to a non-collapsed StaticRange wrapping the shadow
    // host. Only a non-collapsed Range selection can cover `target`.
    if (!hasRangeSelection(sel)) return false;
    const roots = ancestorShadowRoots(target);
    return sel
      .getComposedRanges({ shadowRoots: roots })
      .some((sr) => staticRangeCoversNode(sr, target));
  }
  const root: ShadowRoot & { getSelection?: () => Selection | null } =
    target.getRootNode() as ShadowRoot;
  if (
    typeof root.getSelection === 'function' &&
    selectionRangesCoverNode(root.getSelection(), target)
  ) {
    return true;
  }
  return selectionRangesCoverNode(sel, target);
}

/**
 * A reply preview: the message a reply quotes. `unavailable` is set when
 * that message no longer exists (for example removed by the hub's chat
 * retention policy); `content` is then a placeholder and `senderName` is
 * empty.
 */
export interface ReplyPreviewInfo {
  messageId: string;
  senderName: string;
  content: string;
  unavailable?: boolean;
  /** True when the replied-to message was authored by an agent that has since been deleted. */
  senderDeleted?: boolean;
}

/** The largest box an inline image thumbnail is drawn in, in CSS px. */
export const IMAGE_THUMB_MAX_WIDTH_PX = 320;
export const IMAGE_THUMB_MAX_HEIGHT_PX = 240;

/** Intrinsic pixel size of an image. */
export interface ImageSize {
  width: number;
  height: number;
}

/** The intrinsic size of an image attachment, when its reference carries one. */
export function knownImageSize(ref: AttachmentRefInfo): ImageSize | null {
  if (ref.width && ref.height && ref.width > 0 && ref.height > 0) {
    return { width: ref.width, height: ref.height };
  }
  return null;
}

/**
 * The inline style that reserves an image thumbnail's box before it loads.
 * A known size scales down to fit the thumbnail box, keeping its aspect
 * ratio, and still narrows with the bubble (max-width: 100% in the
 * stylesheet). An unknown size reserves the whole 4:3 thumbnail box and
 * keeps it once the image loads, showing the image inside it at its own
 * shape (object-fit: contain in the stylesheet), so a load never moves the
 * thread. The box has a definite width: a percentage would resolve against
 * the shrink-to-fit button around the image and collapse the box to
 * nothing until the image arrives.
 */
export function imageThumbStyle(size: ImageSize | null): Record<string, string> {
  if (!size) {
    return {
      width: `${IMAGE_THUMB_MAX_WIDTH_PX}px`,
      aspectRatio: `${IMAGE_THUMB_MAX_WIDTH_PX} / ${IMAGE_THUMB_MAX_HEIGHT_PX}`,
    };
  }
  const scale = Math.min(
    1,
    IMAGE_THUMB_MAX_WIDTH_PX / size.width,
    IMAGE_THUMB_MAX_HEIGHT_PX / size.height
  );
  const width = Math.max(1, Math.round(size.width * scale));
  return { width: `${width}px`, aspectRatio: `${size.width} / ${size.height}` };
}

/** Image MIME types rendered inline. */
const IMAGE_MIMES = new Set(['image/jpeg', 'image/png', 'image/gif', 'image/webp']);

/** Non-`text/*` MIME types whose bytes are still text. */
const TEXT_MIMES = new Set([
  'application/json',
  'application/toml',
  'application/xml',
  'application/x-yaml',
  'application/yaml',
]);

/**
 * Markup MIME types and extensions that are strictly download-only
 * (ptone/scion#1098): never rendered as inline images or inline text previews.
 */
const DOWNLOAD_ONLY_ATTACHMENT_MIMES = new Set([
  'text/html',
  'application/xhtml+xml',
  'image/svg+xml',
  'multipart/related',
]);

const DOWNLOAD_ONLY_ATTACHMENT_EXTENSIONS = new Set([
  '.html',
  '.htm',
  '.xhtml',
  '.shtml',
  '.mhtml',
  '.mht',
  '.svg',
]);

/**
 * Extensions treated as text even when the MIME type does not say so — a
 * browser labels plenty of code files `application/octet-stream`.
 */
const TEXT_EXTENSIONS = new Set([
  '.bash',
  '.cfg',
  '.conf',
  '.css',
  '.csv',
  '.env',
  '.go',
  '.ini',
  '.js',
  '.json',
  '.jsx',
  '.log',
  '.md',
  '.markdown',
  '.py',
  '.rs',
  '.sh',
  '.sql',
  '.toml',
  '.ts',
  '.tsx',
  '.txt',
  '.xml',
  '.yaml',
  '.yml',
]);

/** Largest attachment fetched for an inline preview, in bytes. */
const PREVIEW_MAX_BYTES = 512 * 1024;

/** Lines handed to the collapsed slice — the rest needs the overlay. */
const PREVIEW_MAX_LINES = 40;

/** Lines that fit in the 200px slice; beyond this the edge is faded. */
const PREVIEW_VISIBLE_LINES = 9;

/**
 * Map fenced code block language tags to CodeMirror language identifiers.
 * Used by the syntax-highlighting post-processor to replace plain
 * `<pre><code>` blocks with `<scion-code-editor readonly>`.
 */
const CODE_BLOCK_LANGUAGE_MAP: Record<string, string> = {
  typescript: 'typescript',
  ts: 'typescript',
  javascript: 'javascript',
  js: 'javascript',
  go: 'go',
  python: 'python',
  py: 'python',
  json: 'json',
  yaml: 'yaml',
  yml: 'yaml',
  html: 'html',
  css: 'css',
  rust: 'rust',
  rs: 'rust',
  markdown: 'markdown',
  md: 'markdown',
  // CodeMirror shell mode is not bundled; fall back to monospace-only display.
  bash: 'plaintext',
  sh: 'plaintext',
  shell: 'plaintext',
  console: 'plaintext',
};

// ---------------------------------------------------------------------------
// Links in rendered markdown: scion://artifact/ references, @mentions,
// entity references (#1059) and GitHub shortform refs.
//
// Each pass walks the text nodes of the sanitized markup and replaces a
// match with nodes built through the DOM. Tags and attribute values are
// never scanned as text, the patterns see the text itself rather than its
// HTML-escaped form, and no link markup is assembled as a string.
// ---------------------------------------------------------------------------

/** What replaces one match: text runs and elements, in order. */
type LinkPiece = string | Element;

/** An `<a>` with the given attributes (set in this order) and text. */
function linkElement(attrs: Record<string, string>, text: string): HTMLAnchorElement {
  const a = document.createElement('a');
  for (const [name, value] of Object.entries(attrs)) a.setAttribute(name, value);
  a.textContent = text;
  return a;
}

/**
 * Replace each match of `pattern` in `text` with what `build` returns for
 * it. Returns null when nothing matched, so the text node is left alone.
 */
function replaceMatches(
  text: string,
  pattern: RegExp,
  build: (match: RegExpExecArray) => LinkPiece[]
): LinkPiece[] | null {
  // Built per call so the running `lastIndex` is never shared.
  const re = new RegExp(
    pattern.source,
    pattern.flags.includes('g') ? pattern.flags : pattern.flags + 'g'
  );
  const pieces: LinkPiece[] = [];
  let cursor = 0;
  let matched = false;
  let m: RegExpExecArray | null;
  while ((m = re.exec(text)) !== null) {
    if (m[0].length === 0) {
      re.lastIndex++;
      continue;
    }
    matched = true;
    pieces.push(text.slice(cursor, m.index), ...build(m));
    cursor = m.index + m[0].length;
  }
  if (!matched) return null;
  pieces.push(text.slice(cursor));
  return pieces;
}

/**
 * Run one link pass over the text nodes under `root`. An element `skip`
 * matches is stepped over together with everything inside it. `linkify`
 * returns the pieces that replace a text node's text, or null to leave it.
 */
function linkifyTextNodes(
  root: DocumentFragment,
  skip: (el: Element) => boolean,
  linkify: (text: string) => LinkPiece[] | null
): void {
  const walker = document.createTreeWalker(root, NodeFilter.SHOW_ELEMENT | NodeFilter.SHOW_TEXT, {
    acceptNode: (node) => {
      if (node.nodeType !== Node.ELEMENT_NODE) return NodeFilter.FILTER_ACCEPT;
      return skip(node as Element) ? NodeFilter.FILTER_REJECT : NodeFilter.FILTER_SKIP;
    },
  });
  // Collect first: replacing a node while walking would move the walker.
  const texts: Text[] = [];
  for (let node = walker.nextNode(); node; node = walker.nextNode()) texts.push(node as Text);
  for (const node of texts) {
    const pieces = linkify(node.data);
    if (!pieces) continue;
    node.replaceWith(...pieces.filter((p) => p !== ''));
  }
}

/** A skip test for elements with any of these (lowercase) local names. */
function elementsNamed(...names: string[]): (el: Element) => boolean {
  const set = new Set(names);
  return (el) => set.has(el.localName.toLowerCase());
}

interface EntityPattern {
  /** A global regex that matches one entity reference. */
  regex: RegExp;
  /** What replaces a match: the link, with any matched text around it. */
  linkBuilder: (match: RegExpExecArray) => LinkPiece[];
}

/**
 * Configurable entity patterns for deep-linking. Order matters: the first
 * match wins, so more specific patterns must come before less specific ones.
 */
const ENTITY_PATTERNS: EntityPattern[] = [
  // Session IDs: sess_ prefix followed by hex/uuid chars
  {
    regex: /\bsess_([0-9a-fA-F-]{4,36})\b/g,
    linkBuilder: (m) => {
      const id = m[0]; // full match including prefix
      return [
        linkElement(
          {
            class: 'entity-link',
            href: `/sessions/${encodeURIComponent(id)}`,
            title: `Open session ${id}`,
          },
          id
        ),
      ];
    },
  },
  // Bare UUIDs preceded by "session" (case-insensitive)
  {
    regex:
      /(\bsession\s+)([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})\b/gi,
    linkBuilder: (m) => {
      const [, prefix, uuid] = m;
      return [
        prefix,
        linkElement(
          {
            class: 'entity-link',
            href: `/sessions/${encodeURIComponent(uuid)}`,
            title: `Open session ${uuid}`,
          },
          uuid
        ),
      ];
    },
  },
  // Commit SHAs: "commit" followed by 7-40 hex chars
  {
    regex: /(\bcommit\s+)([0-9a-fA-F]{7,40})\b/gi,
    linkBuilder: (m) => {
      const [, prefix, sha] = m;
      return [
        prefix,
        linkElement(
          {
            class: 'entity-link',
            href: `/commits/${encodeURIComponent(sha)}`,
            title: `View commit ${sha}`,
          },
          sha
        ),
      ];
    },
  },
  // File paths: /workspace/... and /scion-volumes/... container paths.
  // The pattern and the "is this actually a file" rule are shared with the
  // recent-files recorder (utils/chat-file-links.ts) so both agree on what
  // counts as a recognized path.
  {
    regex: CONTAINER_PATH_PATTERN,
    linkBuilder: (m) => {
      const path = m[0];
      if (!isRecognizedFilePath(path)) {
        return [path];
      }
      return [
        linkElement(
          {
            class: 'entity-link path-link',
            'data-file-path': path,
            href: '#',
            title: `Open ${path}`,
          },
          path
        ),
      ];
    },
  },
];

/**
 * Raw-text blocker for `styleEntityLinksInText` when `gs://` linking is on.
 * Accepted `gs://` URIs are already wrapped in `<a>` by `styleGcsLinksInText`
 * and stepped over by the entity pass; only rejected `gs://` URIs (e.g. a
 * `?`/`#`/`&` continuation or trailing `/`) reach `styleEntityLinksInText`,
 * where leftmost-wins claims their span as plain text so an inner
 * `/workspace/...` or `sess_...` tail cannot be linked as a separate entity.
 */
const GCS_ENTITY_BLOCKER: EntityPattern = {
  regex: GCS_URI_PATTERN,
  linkBuilder: (m) => [m[0]],
};

/**
 * Turn `gs://` object references in one text node into links. Only run for an
 * agent-sent message — never for a user-sent message. Runs before `@mentions` and
 * other entity links so `@` inside an object name (e.g. `gs://bkt/a:@b`)
 * stays part of the link instead of being split off as a mention. Accepted
 * matches are wrapped in `<a>` (and added to `built` so `@mentions` step over
 * them); rejected matches stay plain text and are shielded from entity tail
 * linking by {@link GCS_ENTITY_BLOCKER}.
 */
function styleGcsLinksInText(text: string, built: WeakSet<Element>): LinkPiece[] | null {
  return replaceMatches(text, GCS_URI_PATTERN, (m) => {
    const boundary = m[1];
    const bucket = m[2];
    const resolved = resolveGcsMatch(m);
    // No valid object at this occurrence (a directory-like trailing '/', or
    // the fragment/query/param continuation rule) — leave the raw matched
    // text unchanged rather than linking a truncated name.
    if (!resolved) return [m[0]];
    const link = buildGcsLinkElement(bucket, resolved.object);
    built.add(link);
    return [boundary, link, resolved.suffix];
  });
}

/**
 * Turn scion://artifact/ references in one text node into links. Only run
 * when artifacts are available (otherwise there is nothing to
 * open). The link opens the artifact preview in place; what the viewer sees
 * is decided by the hub's read check when the preview loads. Each link
 * built is added to `built`, so the @mention pass that follows steps over
 * it and a version suffix (`@2`) stays part of the reference.
 */
function styleArtifactLinksInText(text: string, built: WeakSet<Element>): LinkPiece[] | null {
  return replaceMatches(text, ARTIFACT_REF_PATTERN, (m) => {
    const link = buildArtifactLinkElement(m[0], {
      id: m[1].toLowerCase(),
      seq: m[2] ? Number(m[2]) : 0,
    });
    built.add(link);
    return [link];
  });
}

/**
 * Apply entity link patterns to the text of one text node. Each match is
 * replaced by the pattern's linkBuilder output. Patterns are tried
 * left-to-right through the string; the first match at each position wins.
 * This is intentionally simple: it scans linearly and does not try to
 * handle overlapping matches from different patterns.
 *
 * When `includeGcs` is true, appends {@link GCS_ENTITY_BLOCKER} so any
 * `gs://` URI rejected by `styleGcsLinksInText` still claims its span as
 * plain text instead of letting a later entity pattern link its tail.
 */
function styleEntityLinksInText(text: string, includeGcs: boolean): LinkPiece[] | null {
  // Collect all matches from all patterns, then sort by position.
  const replacements: { start: number; end: number; pieces: LinkPiece[] }[] = [];

  const patterns = includeGcs ? [...ENTITY_PATTERNS, GCS_ENTITY_BLOCKER] : ENTITY_PATTERNS;
  for (const pattern of patterns) {
    // Clone the regex so each call starts from index 0.
    // Ensure the global flag is always set so re.exec() advances lastIndex
    // and cannot loop infinitely on a zero-width or non-advancing match.
    const flags = pattern.regex.flags.includes('g')
      ? pattern.regex.flags
      : pattern.regex.flags + 'g';
    const re = new RegExp(pattern.regex.source, flags);
    let m: RegExpExecArray | null;
    let prevIndex = 0;
    while ((m = re.exec(text)) !== null) {
      replacements.push({
        start: m.index,
        end: m.index + m[0].length,
        pieces: pattern.linkBuilder(m),
      });
      // Safety: if lastIndex did not advance (e.g. zero-length match or
      // missing global flag), break to avoid an infinite loop.
      if (re.lastIndex === prevIndex) break;
      prevIndex = re.lastIndex;
    }
  }

  if (replacements.length === 0) return null;

  // Sort by start position, pick non-overlapping winners (first match wins).
  replacements.sort((a, b) => a.start - b.start);
  const out: LinkPiece[] = [];
  let cursor = 0;
  for (const rep of replacements) {
    if (rep.start < cursor) continue; // overlaps with a prior replacement
    out.push(text.slice(cursor, rep.start), ...rep.pieces);
    cursor = rep.end;
  }
  out.push(text.slice(cursor));
  return out;
}

// ---------------------------------------------------------------------------
// GitHub shortform issue/PR references (owner/repo#N) — auto-link to the
// GitHub issue page. GitHub redirects /issues/N to /pull/N for PRs, so the
// issues URL is correct for both.
// ---------------------------------------------------------------------------

/**
 * Matches `owner/repo#123` shortform GitHub references:
 *   - Owner: a GitHub username/org, `[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})`.
 *   - Repo: `[A-Za-z0-9._-]+`, excluding a repo made up of only dots (`.`,
 *     `..`, ...) — GitHub forbids those as repo names, and without the
 *     exclusion they'd produce a wrong link that the browser silently
 *     resolves to a different URL. A repo merely starting with a dot, like
 *     the real `.github` repo, is unaffected: `(?!\.+#)` only rejects dots
 *     running all the way to `#`.
 *   - Number: one or more digits after `#`.
 *
 * The leading group captures the boundary before the owner instead of using
 * a lookbehind assertion, and the replacement re-emits it unchanged (see
 * `styleGithubRefsInText`). A captured boundary is exactly equivalent to a
 * lookbehind here, because the boundary can never itself be part of a valid
 * match, but it parses on every JS engine that supports `u`-flag `\p{…}`
 * classes — lookbehind additionally needs Safari 16.4+ (Mar 2023), and this
 * is the only regex in `web/src` that would otherwise require it. A
 * lookbehind that an older Safari can't parse is a `SyntaxError` at parse
 * time, which would fail the whole `chat-message` module, not just ref
 * linking — too large a blast radius for a linkifier.
 *
 * The boundary must be the start of the string, or a character that is not
 * a Unicode letter, digit, `_`, `/`, `.`, or `-`. That is what keeps
 * `foo/bar#1` from double-linking inside a URL or file path, keeps
 * `a/b/c#12` from also matching the shorter `b/c#12` tail (a repo can never
 * contain `/`, so a match starting at `a` fails structurally, and a match
 * starting at `b` or `c` is blocked by the preceding `/`), keeps a
 * scheme-less host like `example.com/foo#12` or a dotted prefix like
 * `user.name/repo#1` from matching (blocked by the `.` exclusion, since a
 * GitHub owner can never follow a `.`), keeps a hyphenated prefix like
 * `user.foo-bar/repo#1` from sliding past the `.` and matching `bar/repo#1`
 * at the `-` instead (blocked by the `-` exclusion), and — using
 * `\p{L}`/`\p{N}` with the `u` flag rather than ASCII `\w` — keeps a
 * non-ASCII prefix like `äptone` from letting `ptone/scion#1` match
 * mid-word. The trailing negative lookahead excludes a following Unicode
 * letter, digit, or `_`, so `#2217a` and `#12é` cannot be split into a ref
 * plus stray text.
 */
/** Apply the GitHub-ref pattern to the text of one text node. */
function styleGithubRefsInText(text: string): LinkPiece[] | null {
  return replaceMatches(text, GITHUB_REF_REGEX, (m) => {
    const [, boundary, owner, repo, number] = m;
    const ref = `${owner}/${repo}#${number}`;
    return [
      boundary,
      linkElement(
        {
          class: 'entity-link gh-ref-link',
          href: `https://github.com/${owner}/${repo}/issues/${number}`,
          target: '_blank',
          rel: 'noopener noreferrer',
          title: `Open ${ref} on GitHub`,
        },
        ref
      ),
    ];
  });
}

const MENTION_NON_BOUNDARY_PREV_RE = /[\p{L}\p{N}.@+/`-]/u;

function prevCharBefore(text: string, index: number): { ch: string; start: number } | null {
  if (index <= 0) return null;
  const low = text.charCodeAt(index - 1);
  if (low >= 0xdc00 && low <= 0xdfff && index >= 2) {
    const high = text.charCodeAt(index - 2);
    if (high >= 0xd800 && high <= 0xdbff) {
      return { ch: text.slice(index - 2, index), start: index - 2 };
    }
  }
  return { ch: text.charAt(index - 1), start: index - 1 };
}

function isValidMentionStart(text: string, atIndex: number): boolean {
  let pos = atIndex;
  while (pos > 0 && text.charCodeAt(pos - 1) === 0x5f /* '_' */) {
    pos--;
  }
  const prev = prevCharBefore(text, pos);
  return !prev || !MENTION_NON_BOUNDARY_PREV_RE.test(prev.ch);
}

function isAsciiWordOrUnderscore(code: number): boolean {
  return (
    (code >= 0x30 && code <= 0x39) ||
    (code >= 0x41 && code <= 0x5a) ||
    (code >= 0x61 && code <= 0x7a) ||
    code === 0x5f
  );
}

function isMentionSlugContinue(code: number): boolean {
  return isAsciiWordOrUnderscore(code) || code === 0x2e /* '.' */ || code === 0x2d /* '-' */;
}

function isEmailLocalContinue(code: number): boolean {
  return isMentionSlugContinue(code) || code === 0x2b /* '+' */;
}

function trimTrailingDots(text: string, start: number, end: number): number {
  let cur = end;
  while (cur > start && text.charCodeAt(cur - 1) === 0x2e /* '.' */) {
    cur--;
  }
  return cur;
}

function mentionSpan(slug: string): HTMLSpanElement {
  const span = document.createElement('span');
  span.setAttribute('class', 'mention clickable');
  span.setAttribute('data-mention', slug);
  span.textContent = `@${slug}`;
  return span;
}

/**
 * Wrap @mentions in one text node in styled, clickable spans (ptone/scion#8133):
 * - Non-email `@<slug>` tokens at a valid mention boundary render as `@<slug>`
 *   mentions. When a roster is present (`knownMentionSlugs.size > 0`), only
 *   unambiguous known handles (plus special `@all`) are wrapped; ambiguous or
 *   stale/unknown slugs remain plain text.
 * - `@<email>` tokens render as that user's canonical mention only when `<email>`
 *   resolves to a known Scion user in `knownUsersByEmail`; unknown `@<email>` tokens
 *   are left as literal plain text.
 * - Plain `user@example.com` tokens (without a leading `@` at a mention boundary)
 *   are left untouched.
 *
 * Uses explicit index scanning rather than regex lookbehind so older Safari
 * (<16.4) engines never fail module parsing.
 */
function styleMentionsInText(
  text: string,
  knownUsersByEmail: ReadonlyMap<string, string>,
  knownMentionSlugs?: ReadonlySet<string>
): LinkPiece[] | null {
  if (!text.includes('@')) return null;

  const pieces: LinkPiece[] = [];
  let lastEmitted = 0;
  let cursor = 0;
  let matched = false;

  while (cursor < text.length) {
    const atIndex = text.indexOf('@', cursor);
    if (atIndex < 0) break;

    if (!isValidMentionStart(text, atIndex)) {
      cursor = atIndex + 1;
      continue;
    }

    const tokenStart = atIndex + 1;
    if (tokenStart >= text.length || !isAsciiWordOrUnderscore(text.charCodeAt(tokenStart))) {
      cursor = tokenStart;
      continue;
    }

    let localEnd = tokenStart + 1;
    while (localEnd < text.length && isEmailLocalContinue(text.charCodeAt(localEnd))) {
      localEnd++;
    }

    if (localEnd < text.length && text.charCodeAt(localEnd) === 0x40 /* '@' */) {
      // Candidate `@<local>@<domain>` email mention.
      const domainStart = localEnd + 1;
      if (domainStart >= text.length || !isAsciiWordOrUnderscore(text.charCodeAt(domainStart))) {
        cursor = domainStart;
        continue;
      }
      let domainEnd = domainStart + 1;
      while (domainEnd < text.length && isMentionSlugContinue(text.charCodeAt(domainEnd))) {
        domainEnd++;
      }
      if (domainEnd < text.length && text.charCodeAt(domainEnd) === 0x40 /* '@' */) {
        // Multi-`@` sequence (e.g. `@a@b@c`) — not a valid mention or email.
        while (
          domainEnd < text.length &&
          (isEmailLocalContinue(text.charCodeAt(domainEnd)) ||
            text.charCodeAt(domainEnd) === 0x40) /* '@' */
        ) {
          domainEnd++;
        }
        cursor = domainEnd;
        continue;
      }

      const trimmedDomainEnd = trimTrailingDots(text, domainStart, domainEnd);
      if (trimmedDomainEnd <= domainStart) {
        cursor = domainEnd;
        continue;
      }

      const email = text.slice(tokenStart, trimmedDomainEnd).toLowerCase();
      const resolvedSlug = knownUsersByEmail.get(email);
      if (resolvedSlug) {
        matched = true;
        pieces.push(text.slice(lastEmitted, atIndex), mentionSpan(resolvedSlug));
        lastEmitted = trimmedDomainEnd;
        cursor = trimmedDomainEnd;
      } else {
        // Unknown email: leave `@<email>` as literal plain text.
        cursor = domainEnd;
      }
      continue;
    }

    // Non-email `@<slug>` mention (`[\w.-]+`, without trailing sentence dots).
    let slugEnd = tokenStart + 1;
    while (slugEnd < text.length && isMentionSlugContinue(text.charCodeAt(slugEnd))) {
      slugEnd++;
    }
    const trimmedSlugEnd = trimTrailingDots(text, tokenStart, slugEnd);
    if (trimmedSlugEnd <= tokenStart) {
      cursor = slugEnd;
      continue;
    }

    const slug = text.slice(tokenStart, trimmedSlugEnd);
    if (knownMentionSlugs && knownMentionSlugs.size > 0) {
      const lowerSlug = slug.toLowerCase();
      if (lowerSlug !== 'all' && !knownMentionSlugs.has(lowerSlug)) {
        cursor = slugEnd;
        continue;
      }
    }
    matched = true;
    pieces.push(text.slice(lastEmitted, atIndex), mentionSpan(slug));
    lastEmitted = trimmedSlugEnd;
    cursor = trimmedSlugEnd;
  }

  if (!matched) return null;
  pieces.push(text.slice(lastEmitted));
  return pieces;
}

function isMailtoLink(el: Element): boolean {
  return el.localName.toLowerCase() === 'a' && /^mailto:/i.test(el.getAttribute('href') ?? '');
}

/**
 * `marked`'s GFM autolinker splits `@user@example.com` into a text node ending
 * with `@` followed by `<a href="mailto:user@example.com">user@example.com</a>`.
 * Merge those GFM-autolinked `@<email>` sequences back into plain text before
 * the mention pass so known-user `@<email>` mentions render as mentions and
 * unknown `@<email>` tokens remain plain text as entered, while bare
 * `user@example.com` in prose keeps its ordinary `mailto:` link (ptone/scion#8133).
 */
function unwrapLeadingAtMailtoLinks(root: DocumentFragment): void {
  const anchors = Array.from(root.querySelectorAll('a[href]'));
  for (const a of anchors) {
    if (a.closest('pre, code')) continue;
    const href = a.getAttribute('href') ?? '';
    if (!/^mailto:/i.test(href)) continue;
    const rawAddr = href.slice(7);
    if (!rawAddr || rawAddr.includes('?')) continue;
    if (a.childNodes.length !== 1 || a.firstChild?.nodeType !== Node.TEXT_NODE) continue;
    const linkText = a.textContent ?? '';
    if (linkText.toLowerCase() !== rawAddr.toLowerCase()) continue;

    const prev = a.previousSibling;
    if (!prev || prev.nodeType !== Node.TEXT_NODE) continue;
    const prevText = prev as Text;
    if (!prevText.data.endsWith('@')) continue;
    if (!isValidMentionStart(prevText.data, prevText.data.length - 1)) continue;

    let merged = prevText.data + linkText;
    const next = a.nextSibling;
    if (next && next.nodeType === Node.TEXT_NODE) {
      merged += (next as Text).data;
      next.remove();
    }
    prevText.data = merged;
    a.remove();
  }
}

/**
 * Build a lowercase-email -> display-handle map for known Scion users.
 * Rewrites `@email` -> `@slug` only when the user's display slug is both
 * unambiguous (across humans and agents in scope) and mentionable; otherwise
 * maps `email -> email` so `@email` stays resolvable instead of rewriting to an
 * ambiguous or non-mentionable slug. Mirrors the Hub's inbound rule.
 */
export function buildKnownUsersByEmail(
  members: readonly ChatMessageMember[],
  currentUserId: string,
  agentMembers: readonly MentionRosterAgent[] = []
): ReadonlyMap<string, string> {
  const humans: Array<{ id?: string | undefined; name: string; email: string }> = [];
  const seenEmails = new Set<string>();
  const agentSlugs: string[] = [];

  for (const a of agentMembers) {
    if (a.slug) agentSlugs.push(a.slug);
    if (a.name) agentSlugs.push(a.name);
    if (a.displayName) agentSlugs.push(a.displayName);
  }
  for (const m of members) {
    if (m.kind === 'agent') {
      if (m.slug) agentSlugs.push(m.slug);
      if (m.name) agentSlugs.push(m.name);
      if (m.displayName) agentSlugs.push(m.displayName);
      continue;
    }
    const email = m.email?.trim().toLowerCase() ?? '';
    if (!email || seenEmails.has(email)) continue;
    seenEmails.add(email);
    humans.push({ id: m.id, name: (m.name || m.displayName || '').trim(), email });
  }
  if (currentUserId) {
    const self = peekUser(currentUserId);
    const selfEmail = self?.email?.trim().toLowerCase() ?? '';
    if (self && selfEmail && !seenEmails.has(selfEmail)) {
      seenEmails.add(selfEmail);
      humans.push({
        id: self.id,
        name: (self.displayName || '').trim(),
        email: selfEmail,
      });
    }
  }

  const ambiguous = buildAmbiguousHumanHandles(humans, agentSlugs);
  const map = new Map<string, string>();
  for (const h of humans) {
    const slug = h.name ? toMentionSlug(h.name) : '';
    if (slug && isMentionableHandle(slug) && !ambiguous.has(slug)) {
      map.set(h.email, slug);
    } else {
      map.set(h.email, h.email);
    }
  }
  return map;
}

/** Deterministic content key for a `knownUsersByEmail` map so unchanged human rosters skip markdown re-renders. */
export function knownUsersByEmailKey(map: ReadonlyMap<string, string>): string {
  if (map.size === 0) return '';
  return [...map.entries()]
    .sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))
    .map(([email, slug]) => `${email}\0${slug}`)
    .join('\n');
}

/** Shared empty set for memoized `knownMentionSlugs` props. */
export const EMPTY_KNOWN_MENTION_SLUGS: ReadonlySet<string> = new Set<string>();

/**
 * Build a set of lowercased known mention slugs (project agents and human
 * members) used to roster-gate inline code-span mention promotion
 * (ptone/scion#8783). Only tokens resolving unambiguously to a known project
 * agent or human member (with mentionable slugs) are promoted from inline
 * `<code>@token</code>` to mention pills; unknown or ambiguous tokens stay
 * plain code.
 */
export function buildKnownMentionSlugs(
  members: readonly ChatMessageMember[],
  agentMembers: readonly MentionRosterAgent[] = [],
  currentUserId = ''
): ReadonlySet<string> {
  const slugs = new Set<string>();
  const add = (value: string | undefined): void => {
    const trimmed = value?.trim().toLowerCase() ?? '';
    if (trimmed) slugs.add(trimmed);
  };
  const agentSlugList: string[] = [];
  for (const a of agentMembers) {
    add(a.slug);
    add(a.name);
    add(a.displayName);
    if (a.slug) {
      add(toMentionSlug(a.slug));
      agentSlugList.push(a.slug);
    }
    if (a.name) {
      add(toMentionSlug(a.name));
      agentSlugList.push(a.name);
    }
    if (a.displayName) {
      add(toMentionSlug(a.displayName));
      agentSlugList.push(a.displayName);
    }
  }

  const humans: HumanHandlePrincipal[] = [];
  const seenHumanEmails = new Set<string>();
  for (const m of members) {
    if (m.kind === 'agent') {
      add(m.slug);
      add(m.name);
      add(m.displayName);
      if (m.slug) {
        add(toMentionSlug(m.slug));
        agentSlugList.push(m.slug);
      }
      if (m.name) {
        add(toMentionSlug(m.name));
        agentSlugList.push(m.name);
      }
      if (m.displayName) {
        add(toMentionSlug(m.displayName));
        agentSlugList.push(m.displayName);
      }
      continue;
    }
    const email = (m.email || '').trim().toLowerCase();
    if (email) seenHumanEmails.add(email);
    humans.push({
      id: m.id,
      name: (m.name || m.displayName || '').trim(),
      email,
      kind: 'user',
    });
  }
  if (currentUserId) {
    const self = peekUser(currentUserId);
    const selfName = self?.displayName?.trim() ?? '';
    const selfEmail = self?.email?.trim().toLowerCase() ?? '';
    if (self && (!selfEmail || !seenHumanEmails.has(selfEmail))) {
      humans.push({ id: self.id, name: selfName, email: selfEmail, kind: 'user' });
    }
  }

  const ambiguous = buildAmbiguousHumanHandles(humans, agentSlugList);
  for (const h of humans) {
    const name = h.name ?? '';
    const email = h.email ?? '';
    if (name) {
      const lowerName = name.toLowerCase();
      if (!ambiguous.has(lowerName)) add(lowerName);
      const slug = toMentionSlug(name);
      if (slug && isMentionableHandle(slug) && !ambiguous.has(slug)) {
        add(slug);
      }
    }
    if (email) {
      add(email);
      const at = email.indexOf('@');
      if (at > 0) {
        const local = email.slice(0, at);
        if (!ambiguous.has(local)) add(local);
      }
    }
  }
  return slugs;
}

/** Deterministic content key for a `knownMentionSlugs` set so unchanged rosters skip markdown re-renders. */
export function knownMentionSlugsKey(set: ReadonlySet<string>): string {
  if (set.size === 0) return '';
  return [...set].sort().join('\n');
}

/**
 * Content key for the subset of `set` that can affect mention rendering in
 * `text` (non-email `@<slug>` tokens in prose or inline code spans). Roster
 * churn that only adds or removes handles absent from `text` yields the same
 * key so bubbles skip needless markdown re-renders.
 */
function relevantKnownMentionSlugsKey(text: string, set: ReadonlySet<string>): string {
  if (!text || !text.includes('@')) return '';
  let hasCandidate = false;
  const matched: string[] = [];
  let seen: Set<string> | null = null;
  let cursor = 0;

  const recordIfKnown = (candidate: string): void => {
    if (!candidate || !set.has(candidate)) return;
    if (!seen) seen = new Set<string>();
    if (!seen.has(candidate)) {
      seen.add(candidate);
      matched.push(candidate);
    }
  };

  while (cursor < text.length) {
    const atIndex = text.indexOf('@', cursor);
    if (atIndex < 0) break;

    // Step backward over Markdown backtick delimiters so inline code-span
    // mentions (e.g. `` `@slug` ``, `` ``@slug`` ``) are not rejected by
    // `MENTION_NON_BOUNDARY_PREV_RE` (which excludes `` ` `` in rendered text).
    let boundaryPos = atIndex;
    while (boundaryPos > 0 && text.charCodeAt(boundaryPos - 1) === 0x60 /* '`' */) {
      boundaryPos--;
    }
    if (!isValidMentionStart(text, boundaryPos)) {
      cursor = atIndex + 1;
      continue;
    }

    const tokenStart = atIndex + 1;
    if (tokenStart >= text.length || !isAsciiWordOrUnderscore(text.charCodeAt(tokenStart))) {
      cursor = tokenStart;
      continue;
    }

    let localEnd = tokenStart + 1;
    while (localEnd < text.length && isEmailLocalContinue(text.charCodeAt(localEnd))) {
      localEnd++;
    }

    if (localEnd < text.length && text.charCodeAt(localEnd) === 0x40 /* '@' */) {
      // Email mention (`@<local>@<domain>`): gated by `knownUsersByEmail`, not `knownMentionSlugs`.
      let domainEnd = localEnd + 1;
      while (
        domainEnd < text.length &&
        (isEmailLocalContinue(text.charCodeAt(domainEnd)) ||
          text.charCodeAt(domainEnd) === 0x40) /* '@' */
      ) {
        domainEnd++;
      }
      cursor = domainEnd;
      continue;
    }

    let slugEnd = tokenStart + 1;
    while (slugEnd < text.length && isMentionSlugContinue(text.charCodeAt(slugEnd))) {
      slugEnd++;
    }
    const trimmedSlugEnd = trimTrailingDots(text, tokenStart, slugEnd);
    cursor = slugEnd;
    if (trimmedSlugEnd <= tokenStart) continue;

    hasCandidate = true;
    const lowerSlug = text.slice(tokenStart, trimmedSlugEnd).toLowerCase();
    recordIfKnown(lowerSlug);
    if (lowerSlug.endsWith('_')) {
      recordIfKnown(lowerSlug.replace(/_+$/, ''));
    }
  }

  if (!hasCandidate) return '';
  if (set.size === 0) return '0:';
  if (matched.length === 0) return '1:';
  matched.sort();
  return `1:${matched.join('\n')}`;
}

const CODE_SPAN_BOUNDARY_WORD_RE = /[\p{L}\p{N}_-]/u;

const BLOCK_BOUNDARY_TAGS = new Set([
  'p',
  'div',
  'li',
  'pre',
  'blockquote',
  'td',
  'th',
  'h1',
  'h2',
  'h3',
  'h4',
  'h5',
  'h6',
  'dd',
  'dt',
]);

function getAdjacentBoundaryText(code: Element, direction: 'prev' | 'next'): string {
  let cur: Element | null = code;
  while (cur) {
    let sibling = direction === 'prev' ? cur.previousSibling : cur.nextSibling;
    while (sibling && sibling.nodeType === Node.TEXT_NODE && (sibling as Text).data.length === 0) {
      sibling = direction === 'prev' ? sibling.previousSibling : sibling.nextSibling;
    }
    if (sibling) {
      return sibling.nodeType === Node.TEXT_NODE ? (sibling as Text).data : '';
    }
    const parent: Element | null = cur.parentElement;
    if (!parent || BLOCK_BOUNDARY_TAGS.has(parent.localName.toLowerCase())) {
      break;
    }
    cur = parent;
  }
  return '';
}

function hasAdjacentWordChar(code: Element): boolean {
  const prevText = getAdjacentBoundaryText(code, 'prev');
  if (prevText.length > 0) {
    const last = prevText.charAt(prevText.length - 1);
    if (CODE_SPAN_BOUNDARY_WORD_RE.test(last) || last === '@') {
      return true;
    }
  }
  const nextText = getAdjacentBoundaryText(code, 'next');
  if (nextText.length > 0) {
    const first = nextText.charAt(0);
    if (CODE_SPAN_BOUNDARY_WORD_RE.test(first) || first === '@') {
      return true;
    }
  }
  return false;
}

const SKIP_CODE_SPAN_ANCESTORS = new Set(['pre', 'blockquote', 'a']);

function hasAncestorTag(el: Element, tags: ReadonlySet<string>): boolean {
  for (let cur: Element | null = el.parentElement; cur; cur = cur.parentElement) {
    if (tags.has(cur.localName.toLowerCase())) return true;
  }
  return false;
}

/**
 * Promote standalone inline `<code>@token</code>` elements (outside `<pre>`,
 * `<blockquote>`, and `<a>`) to clickable mention pills when `token` matches
 * the exact single-mention grammar AND resolves to a known project agent or
 * human member (ptone/scion#8783). Unknown tokens (e.g. `` `@state` ``) and
 * multi-token spans stay plain `<code>`.
 */
function promoteCodeSpanMentions(
  root: DocumentFragment,
  knownUsersByEmail: ReadonlyMap<string, string>,
  knownMentionSlugs: ReadonlySet<string>
): void {
  const codes = Array.from(root.querySelectorAll('code'));
  for (const code of codes) {
    if (hasAncestorTag(code, SKIP_CODE_SPAN_ANCESTORS)) continue;
    if (code.childNodes.length !== 1 || code.firstChild?.nodeType !== Node.TEXT_NODE) continue;
    if (hasAdjacentWordChar(code)) continue;

    const token = parseCodeSpanMention(code.textContent ?? '');
    if (!token) continue;

    const lower = token.toLowerCase();
    if (token.includes('@')) {
      const resolvedSlug = knownUsersByEmail.get(lower);
      if (resolvedSlug) {
        code.replaceWith(mentionSpan(resolvedSlug));
      }
      continue;
    }

    if (knownMentionSlugs.has(lower)) {
      code.replaceWith(mentionSpan(token));
    }
  }
}

/**
 * Rewrite Markdown `<a href>` and `<img src>` elements targeting recognized
 * container file paths (`/scion-volumes/<dir>/...` or `/workspace/...`) while
 * the fragment is still inert (before `document.adoptNode`), so the browser
 * never requests the Hub origin for those paths.
 *
 * - Links to recognized safe container files become `.entity-link.path-link`
 *   anchors opening the in-chat viewer while preserving the link label.
 * - Images to recognized safe raster container files resolve through the
 *   existing authenticated file-preview API (`buildFileApiUrl` + `?view=true`)
 *   when `projectId` is available and valid; otherwise (missing/unsafe
 *   `projectId`, or non-raster extensions like `.svg`) they degrade gracefully
 *   to a `.path-link` (or plain text if already inside an anchor).
 * - Unrecognized/invalid `/scion-volumes/` or `/workspace/` image sources
 *   (e.g. directories, traversal, encoded variants) degrade to plain alt text
 *   without linking to the viewer or hitting the Hub origin.
 */
function rewriteContainerPathElements(root: DocumentFragment, projectId: string): void {
  const doc = root.ownerDocument;
  for (const a of Array.from(root.querySelectorAll('a[href]'))) {
    const parsed = parseRecognizedContainerPath(a.getAttribute('href') ?? '');
    if (!parsed) continue;
    a.setAttribute('href', '#');
    a.removeAttribute('target');
    a.removeAttribute('rel');
    a.classList.add('entity-link', 'path-link');
    a.setAttribute('data-file-path', parsed.path);
    if (!a.getAttribute('title')) {
      a.setAttribute('title', `Open ${parsed.path}`);
    }
  }

  for (const img of Array.from(root.querySelectorAll('img'))) {
    const rawSrc = img.getAttribute('src') ?? '';
    const parsed = parseRecognizedContainerPath(rawSrc);
    if (!parsed) {
      if (isContainerPathPrefix(rawSrc)) {
        img.replaceWith(doc.createTextNode(img.getAttribute('alt') ?? ''));
      }
      continue;
    }

    const fileName = parsed.path.split('/').pop() ?? '';
    if (projectId && isSafeInlineRasterImage(fileName)) {
      try {
        const apiUrl = `${buildFileApiUrl(projectId, parsed.target)}?view=true`;
        img.setAttribute('src', apiUrl);
        img.setAttribute('loading', 'lazy');
        if (img.closest('a') === null) {
          img.classList.add('path-image');
          img.setAttribute('data-file-path', parsed.path);
        }
        continue;
      } catch {
        // Unsafe projectId or target — fall through to graceful degradation.
      }
    }

    const alt = (img.getAttribute('alt') ?? '').trim();
    const label = alt || parsed.path;
    if (img.closest('a') === null) {
      const link = doc.createElement('a');
      link.setAttribute('class', 'entity-link path-link');
      link.setAttribute('data-file-path', parsed.path);
      link.setAttribute('href', '#');
      link.setAttribute('title', `Open ${parsed.path}`);
      link.textContent = label;
      img.replaceWith(link);
    } else {
      img.replaceWith(doc.createTextNode(label));
    }
  }
}

/**
 * Rewrites sanitized `<a href="scion://artifact/<uuid>[@<seq>]">` links
 * produced by labeled Markdown links into the same in-place preview anchors
 * that `styleArtifactLinksInText` builds for bare references.
 */
function rewriteArtifactLinkElements(root: DocumentFragment): void {
  for (const a of Array.from(root.querySelectorAll('a[href]'))) {
    const parsed = parseStrictArtifactHref(a.getAttribute('href') ?? '');
    if (!parsed) continue;
    a.setAttribute('href', '#');
    a.removeAttribute('target');
    a.removeAttribute('rel');
    a.classList.add('entity-link', 'artifact-link');
    a.setAttribute('data-artifact-id', parsed.id);
    if (parsed.seq > 0) {
      a.setAttribute('data-artifact-seq', String(parsed.seq));
    } else {
      a.removeAttribute('data-artifact-seq');
    }
    if (!a.getAttribute('title')) {
      a.setAttribute('title', 'Open artifact');
    }
  }
}

/**
 * Turn references in rendered, sanitized markdown into links, in this
 * order: artifact references (when `artifacts`), `gs://` object references
 * (when `gcs`), @mentions, entity references, then GitHub shortform refs.
 * What each pass steps over:
 *
 * - Artifact references: code (`<pre>`, `<code>`) and existing links.
 * - `gs://` object references: `<pre>` fences and existing links. Inline
 *   `<code>` is not stepped over, so a `gs://` path inside backticks still
 *   links.
 * - @mentions: code, `mailto:` links, and the artifact / `gs://` links just
 *   built. Non-`mailto:` markdown links are not stepped over, so an `@name`
 *   in a markdown link's text is still styled. When `codeSpanMentions` is
 *   enabled, standalone inline `<code>@token</code>` elements whose token
 *   resolves against `knownMentionSlugs` / `knownUsersByEmail` are also
 *   promoted to mention pills.
 * - Entity references: `<pre>` fences and existing links. Inline `<code>`
 *   is not stepped over, so a file path inside backticks still links.
 * - GitHub refs: code and existing links; a ref inside backticks is
 *   literal text.
 *
 * Works in place on the nodes the markdown renderer returned, with DOM calls
 * only: link text is set as text, never parsed as markup.
 */
function linkifyRenderedFragment(
  root: DocumentFragment,
  opts: {
    artifacts: boolean;
    gcs: boolean;
    knownUsersByEmail: ReadonlyMap<string, string>;
    codeSpanMentions: boolean;
    knownMentionSlugs: ReadonlySet<string>;
  }
): void {
  const isCode = elementsNamed('pre', 'code');
  const protectedLinks = new WeakSet<Element>(root.querySelectorAll('a.artifact-link'));
  if (opts.artifacts) {
    linkifyTextNodes(root, elementsNamed('pre', 'code', 'a'), (text) =>
      styleArtifactLinksInText(text, protectedLinks)
    );
  }
  if (opts.gcs) {
    linkifyTextNodes(root, elementsNamed('pre', 'a'), (text) =>
      styleGcsLinksInText(text, protectedLinks)
    );
  }
  unwrapLeadingAtMailtoLinks(root);
  linkifyTextNodes(
    root,
    (el) => isCode(el) || protectedLinks.has(el) || isMailtoLink(el),
    (text) => styleMentionsInText(text, opts.knownUsersByEmail, opts.knownMentionSlugs)
  );
  if (opts.codeSpanMentions) {
    promoteCodeSpanMentions(root, opts.knownUsersByEmail, opts.knownMentionSlugs);
  }
  for (const el of root.querySelectorAll('.mention[data-mention]')) {
    if (!el.closest('a, button')) {
      el.setAttribute('tabindex', '0');
      el.setAttribute('role', 'button');
    }
  }
  linkifyTextNodes(root, elementsNamed('pre', 'a'), (text) =>
    styleEntityLinksInText(text, opts.gcs)
  );
  linkifyTextNodes(root, elementsNamed('pre', 'a', 'code'), styleGithubRefsInText);
}

/** True when the file is a Markdown document. */
function isMarkdownFile(name: string): boolean {
  return isMarkdownFileName(name);
}

/**
 * True when an attachment holds text small enough to preview inline. Oversized
 * files stay download-only: a preview must not pull megabytes into the thread.
 */
export function isTextPreviewable(ref: AttachmentRefInfo): boolean {
  if (IMAGE_MIMES.has(ref.mime) || ref.size > PREVIEW_MAX_BYTES) return false;
  const mime = ref.mime.split(';')[0].trim().toLowerCase();
  if (DOWNLOAD_ONLY_ATTACHMENT_MIMES.has(mime)) return false;
  const normalizedName = ref.name.replace(/[\s.]+$/, '');
  const ext = extensionOf(normalizedName);
  const adsExt = normalizedName.includes(':')
    ? extensionOf(normalizedName.split(':', 1)[0].replace(/[\s.]+$/, ''))
    : '';
  if (
    DOWNLOAD_ONLY_ATTACHMENT_EXTENSIONS.has(ext) ||
    DOWNLOAD_ONLY_ATTACHMENT_EXTENSIONS.has(adsExt)
  ) {
    return false;
  }
  if (mime.startsWith('text/') || TEXT_MIMES.has(mime)) return true;
  return TEXT_EXTENSIONS.has(ext);
}

/** First `max` lines of `text`, used for the collapsed slice. */
function firstLines(text: string, max: number): string {
  const lines = text.split('\n');
  return lines.length <= max ? text : lines.slice(0, max).join('\n');
}

/** Load state of one attachment preview. */
interface PreviewState {
  status: 'loading' | 'ready' | 'error';
  text?: string;
  error?: string;
}

/**
 * Fetched attachment bodies keyed by attachment ID. Shared across message
 * instances so scrolling back to a message costs nothing, and bounded so a
 * long-lived thread cannot grow it without limit.
 */
const CONTENT_CACHE_LIMIT = 40;
const contentCache = new Map<string, string>();
const contentInFlight = new Map<string, Promise<string>>();

/** Fetch an attachment body as text, de-duplicating concurrent requests. */
async function fetchAttachmentText(id: string): Promise<string> {
  const cached = contentCache.get(id);
  if (cached !== undefined) return cached;

  let pending = contentInFlight.get(id);
  if (!pending) {
    pending = (async () => {
      // stream=1: the hub serves the bytes itself instead of redirecting to
      // object storage, which fetch() could not follow (cross-origin).
      const res = await apiFetch(`${attachmentURL(id)}?stream=1`);
      if (!res.ok) throw new Error(`Preview unavailable (HTTP ${res.status})`);
      return res.text();
    })();
    contentInFlight.set(id, pending);
  }

  try {
    const text = await pending;
    if (contentCache.size >= CONTENT_CACHE_LIMIT) {
      // A Map iterates in insertion order, so the first key is the oldest.
      for (const oldest of contentCache.keys()) {
        contentCache.delete(oldest);
        break;
      }
    }
    contentCache.set(id, text);
    return text;
  } finally {
    contentInFlight.delete(id);
  }
}

/** Download/preview URL for an attachment. */
function attachmentURL(id: string): string {
  return `/api/v1/chat/attachments/${encodeURIComponent(id)}`;
}

@customElement('scion-chat-message')
export class ScionChatMessage extends LitElement {
  /**
   * Re-renders this message when the effective display zone changes
   * (review R2-1), so a thread already on screen when the preference
   * loads or changes doesn't stay stuck in the browser zone.
   */
  readonly _zone = new DisplayZoneController(this);

  /** The message body text. */
  @property()
  body = '';

  /** Sender display name. */
  @property()
  sender = '';

  /** Whether this is a message from the agent (left-aligned) or user (right-aligned). */
  @property({ type: Boolean })
  fromAgent = false;

  /**
   * Whether the viewer starred this message.
   * Shows a small, noninteractive filled star in the message meta; the
   * Star/Unstar toggle lives in the message menu.
   */
  @property({ type: Boolean })
  starred = false;

  /**
   * Aggregated emoji reactions for this message, passed as a stable per-message
   * object from `<scion-chat-thread>`'s reactions map (design §3.6).
   */
  @property({ attribute: false })
  reactions: MessageReactions | undefined = undefined;

  /**
   * Whether the viewer can add or remove reactions on this message.
   * False for read-only project members (chips remain visible but disabled,
   * and no add-reaction button is shown).
   */
  @property({ type: Boolean })
  canReact = false;

  @state()
  private reactionPickerOpen = false;

  @state()
  private reactionPickerActiveIdx = 0;

  private _reactionPickerAnchorEl: HTMLElement | null = null;
  private _pendingReactionFocusFallback = false;
  private _boundReactionOutsideClick: ((e: PointerEvent) => void) | null = null;

  /**
   * Show the message's More actions button:
   * the keyboard entry to the message menu. The thread makes one message's
   * button the list's single tab stop (`actionsTabIndex` 0, the others
   * -1) and moves it with the arrow keys. It is always visible: bare dots
   * in the upper-right corner inside the bubble.
   */
  @property({ type: Boolean })
  actionsEnabled = false;

  /** The tab index of the More actions button (set by the thread). */
  @property({ type: Number })
  actionsTabIndex = -1;

  /** The message menu is open for this message (the button's aria-expanded). */
  @property({ type: Boolean })
  actionsExpanded = false;

  /** The More actions button, when rendered. */
  get actionsButton(): HTMLButtonElement | null {
    return this.renderRoot?.querySelector<HTMLButtonElement>('button.msg-actions') ?? null;
  }

  /**
   * Whether the message's actual sender is an agent, independent of
   * `fromAgent`. v2 chat-thread computes `fromAgent` as "not me" (any
   * sender other than the current viewer, including another *user*) for
   * layout purposes; gs:// linkification needs the real sender kind, since
   * "user-sent messages never link" means any user, not just the viewer.
   */
  @property({ type: Boolean })
  senderIsAgent = false;

  /** Agent slug for avatar generation. */
  @property()
  agentSlug = '';

  /** Sender unique ID for avatar colour hashing (avoids collisions from similar names). */
  @property()
  senderId = '';

  /**
   * The store message id, set by chat-thread from the rendered message's
   * `id`. Carried on a `gcs-link-click` event so the hub can derive the
   * sender's SA from a message the viewer is authorized to read, without a
   * client-supplied agent or SA identifier.
   */
  @property()
  messageId = '';

  /** Sender display name for v2 multi-sender rendering. */
  @property()
  senderName = '';

  /** Resolved agent avatar from cached member data (when Hub avatars are enabled). */
  @property({ attribute: false })
  senderAvatar?: ResolvedAgentAvatar;

  /** Resolved project ID for this message, used to preview inline shared-path images. */
  @property({ type: String })
  projectId = '';

  /** Profile image URL for human senders from the thread's members list. */
  @property()
  senderAvatarUrl = '';

  /** True when this message was authored by an agent that has since been deleted. */
  @property({ type: Boolean })
  senderDeleted = false;

  /** Timestamp string. */
  @property()
  timestamp = '';

  /** Whether to show the sender header (false when grouped with previous message). */
  @property({ type: Boolean })
  showHeader = true;

  /** Whether this message is marked urgent. */
  @property({ type: Boolean })
  urgent = false;

  /** Whether this message was broadcasted. */
  @property({ type: Boolean })
  broadcasted = false;

  /** Channel provenance (e.g. "discord", "telegram"). */
  @property()
  channel = '';

  /** Message type (e.g. "assistant-reply", "state-change"). */
  @property()
  messageType = '';

  /** Dispatch state: "pending", "dispatched", or "failed". */
  @property()
  dispatchState = '';

  /**
   * When true and `dispatchState === 'no_recipient'`, suppress the full inline
   * "Not delivered to any agent" notice and render only a subtle icon
   * indicator with a hover tooltip (ptone/scion#10880).
   */
  @property({ type: Boolean })
  suppressNoRecipientNotice = false;

  /** A decision prompt's decisions (web.decisions; absent while off). */
  @property({ type: Array })
  decisions: DecisionView[] | undefined = undefined;

  /** A decision prompt's intro, shown instead of the body when the card renders. */
  @property()
  decisionIntro: string | undefined = undefined;

  /** A decision prompt's answer mode. */
  @property()
  answerMode: DecisionAnswerMode | undefined = undefined;

  /** Whether the viewer can answer the prompt's asker (design §4.5). */
  @property({ attribute: false })
  answerability: AskerAnswerability | undefined = undefined;

  /** Display label of the conversation (e.g. `#release` or `your DM`), forwarded to decision cards. */
  @property()
  conversationLabel = '';

  /** A decision-response's one-click answer (web.decisions; absent while off). */
  @property({ attribute: false })
  decisionResponse: DecisionResponseView | undefined = undefined;

  /** A decision-response's set submit (web.decisions; absent while off). */
  @property({ attribute: false })
  decisionResponseSet: DecisionResponseSetView | undefined = undefined;

  /** Reason for dispatch failure. */
  @property()
  dispatchFailureReason = '';

  /**
   * Machine-readable dispatch failure code, e.g. "agent_unreachable"
   * (nc-delivery-unreachable). May be empty for history rows sent before this
   * field existed; renderDeliveryState() falls back to matching the reason
   * prefix in that case.
   */
  @property()
  dispatchFailureCode = '';

  /**
   * True when the DM peer's read watermark has reached this message. Replaces
   * the single-check "Accepted" indicator with a double-check "Seen".
   */
  @property({ type: Boolean })
  seen = false;

  /**
   * True when the sender requested "Send with interruption" but the hub
   * downgraded the primary dispatch to a normal queued/buffered message
   * because the agent was not running yet (ptone/scion#2832).
   */
  @property({ type: Boolean })
  interruptDowngraded = false;

  /** Agent slug the message was routed to (shown in bubble header). */
  @property()
  routedTo = '';

  /** File attachment paths (wave-1 agent-style). */
  @property({ type: Array })
  attachments: string[] = [];

  /**
   * Structured attachment refs (wave-2 W7).
   * Each entry has {id, name, mime, size}.
   */
  @property({ type: Array })
  attachmentRefs: AttachmentRefInfo[] = [];

  /**
   * Artifact references on this message, as the hub resolved them for the
   * viewer (ptone/scion#3224). An unavailable one carries no title.
   */
  @property({ type: Array })
  artifactRefs: MessageArtifactRef[] = [];

  /**
   * Whether the caller has publish rights to save an attachment as an artifact
   * (ptone/scion#4598, #4599). When false, "Save as artifact…" is disabled.
   */
  @property({ type: Boolean })
  canPublishArtifacts = true;

  /** Reply preview data: the message this one is replying to. */
  @property({ type: Object })
  replyPreview: ReplyPreviewInfo | null = null;

  /** When set, indicates the message was edited at this timestamp. */
  @property()
  editedAt = '';

  /** When set, indicates the message was soft-deleted. */
  @property()
  deletedAt = '';

  /** Sender's project slug for cross-project provenance display. */
  @property()
  senderProjectSlug = '';

  /**
   * The user who authorized a message sent with an agent delegated
   * credential (.design/agent-delegation.md §14.5). The sender stays the
   * agent; the message shows "authorized by <user>". Empty otherwise.
   */
  @property()
  authorizingUserId = '';

  /** The delegation grant of a message sent with an agent delegated credential. */
  @property()
  delegationGrantId = '';

  /** The authorizing user's display name, email or ID, once resolved. */
  @state()
  private authorizerName = '';

  /** The signed-in user's id; the artifact preview shows their artifacts' owner as "You". */
  @property()
  currentUserId = '';

  /** Whether this message is rendered in a direct (1:1 DM) conversation (§4.14). */
  @property({ type: Boolean })
  isDirectConversation = false;

  /** Message recipient string (e.g. "user:alice@example.com") for single-addressed-human checks. */
  @property()
  recipient = '';

  /** Message recipient ID for single-addressed-human checks. */
  @property()
  recipientId = '';

  /** Signed-in viewer's resolved execution container state (for Markdown Execute). */
  @property({ attribute: false })
  execContainer: CommandRequestExecContainerView | null = null;

  /**
   * Known roster members on the thread/hub, used to resolve `@<email>` mentions
   * to known Scion users while leaving unknown emails unstyled (ptone/scion#8133).
   */
  @property({ type: Array })
  members: readonly ChatMessageMember[] = [];

  /**
   * Pre-computed lowercase-email -> canonical-mention-slug map supplied by
   * `<scion-chat-thread>` (memoized on human entries so agent-only roster
   * snapshots do not re-render every bubble's markdown). When null, derived
   * from `members` and `currentUserId`.
   */
  @property({ attribute: false })
  knownUsersByEmail: ReadonlyMap<string, string> | null = null;

  /**
   * Pre-computed lowercased known-mention-slug set (agents + human members)
   * supplied by `<scion-chat-thread>` to roster-gate inline code-span mention
   * promotion when `hub.code_span_mentions` is enabled. When null, derived
   * from `members` and `currentUserId`.
   */
  @property({ attribute: false })
  knownMentionSlugs: ReadonlySet<string> | null = null;

  /**
   * The rendered body: a `.md-content` element holding the markdown
   * renderer's nodes, or null to show the body as plain text. Built once per
   * body, and kept as one element so later renders move it rather than
   * rebuild it.
   */
  @state()
  private renderedContent: HTMLElement | null = null;

  /** Preview load state per attachment ID. Replaced, never mutated. */
  @state()
  private previews: ReadonlyMap<string, PreviewState> = new Map();

  /**
   * Target shown in the full-height overlay, if any. Built once, at open
   * time, and kept as the same object reference across this component's
   * re-renders — `<scion-chat-file-preview>` refetches and resets its
   * Source/Rendered toggle whenever `.target` changes identity, so rebuilding
   * a fresh object literal here on every render (reactions, read receipts,
   * SSE edits, a parent re-render) would spuriously refetch and reset an
   * overlay the user already has open.
   */
  @state()
  private expandedTarget: PreviewTarget | null = null;

  /**
   * Per-attachment toggle: true = show raw source, false/absent = show
   * rendered preview (only meaningful for markdown files).
   */
  @state()
  private mdSourceView: ReadonlyMap<string, boolean> = new Map();

  /**
   * Tracks which attachment IDs have a "Copied!" feedback timer active,
   * so the button shows a check icon instead of the clipboard icon.
   */
  @state()
  private copiedIds: ReadonlySet<string> = new Set();

  private copyTimers = new Map<string, ReturnType<typeof setTimeout>>();

  private renderTaskId = 0;

  private previewObserver: IntersectionObserver | null = null;
  private observedPreviews = new WeakSet<Element>();

  /** Markdown Execute confirm dialog state (§4.14). */
  @state()
  private mdExecuteDialogOpen = false;

  @state()
  private mdExecuteScript = '';

  @state()
  private mdExecuteLangTag = '';

  @state()
  private mdExecuteSubmitting = false;

  @state()
  private mdExecuteError = '';

  private mdExecuteActiveWrapper: HTMLElement | null = null;
  private mdExecuteIdempotencyKey = '';
  private mdRawScripts = new WeakMap<HTMLElement, string>();
  private mdBlockRunsByWrapper = new WeakMap<
    HTMLElement,
    { request: CommandRequestView; run: CommandRequestRunView }
  >();
  private mdWrappersByRowId = new Map<string, HTMLElement>();

  static override styles = css`
    :host {
      display: block;
    }

    .message-wrapper {
      display: flex;
      gap: 0.5rem;
      padding: 0.125rem 1rem;
      position: relative;
    }

    .message-wrapper.from-user {
      flex-direction: row-reverse;
    }

    .message-wrapper.from-agent {
      flex-direction: column;
      align-items: flex-start;
      gap: 0.25rem;
    }

    .agent-header-row {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      min-width: 0;
      max-width: 100%;
    }

    .agent-header-row .avatar {
      margin-top: 0;
    }

    .agent-header-row .bubble-header {
      margin-bottom: 0;
      flex-wrap: wrap;
    }

    .message-wrapper.grouped {
      padding-top: 0;
    }

    /* Avatar */
    .avatar {
      width: 2rem;
      height: 2rem;
      border-radius: 50%;
      display: flex;
      align-items: center;
      justify-content: center;
      font-size: var(--chat-fs-base);
      font-weight: 700;
      color: #fff;
      flex-shrink: 0;
      text-transform: uppercase;
      margin-top: 0.125rem;
    }

    .avatar-portrait {
      width: 35px;
      height: 35px;
      display: inline-flex;
      align-items: center;
      justify-content: center;
      flex-shrink: 0;
      background: transparent;
    }

    .avatar-portrait.deleted {
      opacity: 0.55;
      filter: grayscale(1);
    }

    /* Bubble */
    .bubble {
      max-width: min(70%, 600px);
      min-width: 3rem;
      position: relative;
    }

    /* A decision-response or secret-response is a compact line in the responder's lane (design §4.6). */
    .decision-response-row,
    .secret-response-row {
      display: flex;
      padding: 0.25rem 1rem;
    }

    .decision-response-row.own,
    .secret-response-row.own {
      justify-content: flex-end;
    }

    .decision-response-row.other,
    .secret-response-row.other {
      justify-content: flex-start;
      padding-left: 3.5rem;
    }

    .secret-response-line {
      display: flex;
      align-items: flex-start;
      gap: 0.45rem;
      max-width: 640px;
      padding: 0.35rem 0.65rem;
      border-radius: var(--scion-radius);
      background: var(--scion-bg);
      border: 1px solid var(--scion-border);
      font-size: var(--chat-fs-sm, 0.875rem);
      color: var(--scion-text-secondary);
      line-height: 1.5;
    }

    .secret-response-line sl-icon {
      flex-shrink: 0;
      margin-top: 0.2rem;
      color: var(--scion-primary);
    }

    .secret-response-body {
      min-width: 0;
      overflow-wrap: anywhere;
    }

    .secret-response-body .md-content p:first-child {
      margin-top: 0;
    }

    .secret-response-body .md-content p:last-child {
      margin-bottom: 0;
    }

    .secret-request-status {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      padding: 0.65rem 0.85rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      background: var(--scion-surface);
      font-size: var(--chat-fs-sm, 0.875rem);
      color: var(--scion-text-secondary);
    }

    .secret-request-status.error {
      background: var(--scion-error-bg);
      color: var(--scion-error-text);
    }

    .secret-request-status sl-icon {
      flex-shrink: 0;
    }

    .md-content + scion-chat-command-request,
    .plain-text + scion-chat-command-request {
      margin-top: 0.5rem;
    }

    .command-request-status {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      padding: 0.65rem 0.85rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-lg);
      background: var(--scion-surface);
      font-size: var(--chat-fs-sm, 0.875rem);
      color: var(--scion-text-secondary);
    }

    .command-request-status.error {
      background: var(--scion-error-bg);
      color: var(--scion-error-text);
    }

    .command-request-status sl-icon {
      flex-shrink: 0;
    }

    /* A choice card needs room for its buttons (design §4.1). */
    .bubble.decision {
      max-width: min(100%, 640px);
      width: 100%;
    }

    .bubble-header {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      margin-bottom: 0.125rem;
    }

    .sender-name {
      font-size: var(--chat-fs-base);
      font-weight: 600;
      color: var(--scion-text, #1e293b);
    }

    .sender-name.deleted {
      color: var(--scion-text-muted, #64748b);
      opacity: 0.7;
    }

    .avatar.deleted {
      opacity: 0.5;
    }

    .msg-time {
      font-size: var(--chat-fs-sm);
      color: var(--scion-text-muted, #64748b);
      white-space: nowrap;
    }

    .routed-to {
      color: var(--scion-text-muted, #64748b);
      font-size: var(--chat-fs-sm);
      font-weight: 400;
    }

    .authorized-by {
      font-size: var(--chat-fs-sm);
      font-weight: 400;
      color: var(--scion-text-muted, #64748b);
      margin-bottom: 0.125rem;
    }

    .cross-project-label {
      font-size: var(--chat-fs-sm);
      font-weight: 400;
      color: var(--sl-color-success-700, #15803d);
      background: var(--sl-color-success-50, #f0fdf4);
      padding: 0 0.375rem;
      border-radius: var(--scion-radius-sm);
      white-space: nowrap;
    }

    .bubble-content {
      padding: 0.5rem 0.75rem;
      border-radius: var(--scion-radius-lg);
      line-height: 1.5;
      font-size: var(--chat-fs-lg);
      overflow-wrap: break-word;
    }

    .from-agent .bubble-content {
      background: var(--scion-bg-subtle, #f1f5f9);
      color: var(--scion-text, #1e293b);
      border-top-left-radius: var(--scion-radius-sm);
    }

    .from-user .bubble-content {
      background: var(--scion-primary-tint, #eff6ff);
      color: var(--scion-text, #1e293b);
      border-top-right-radius: var(--scion-radius-sm);
    }

    .from-user .bubble-header {
      justify-content: flex-end;
    }

    /* Pre-formatted (plain) text */
    .plain-text {
      white-space: pre-wrap;
      font-family: inherit;
    }

    /* Markdown content styles */
    .md-content {
      overflow-wrap: break-word;
    }

    .md-content p {
      margin: 0 0 0.5em;
    }

    .md-content p:last-child {
      margin-bottom: 0;
    }

    .md-content h1,
    .md-content h2,
    .md-content h3,
    .md-content h4 {
      margin: 0.75em 0 0.25em;
      font-weight: 600;
      line-height: 1.3;
    }

    .md-content h1:first-child,
    .md-content h2:first-child,
    .md-content h3:first-child {
      margin-top: 0;
    }

    .md-content h1 {
      font-size: var(--chat-fs-4xl);
    }
    .md-content h2 {
      font-size: var(--chat-fs-3xl);
    }
    .md-content h3 {
      font-size: var(--chat-fs-2xl);
    }

    .md-content a {
      color: var(--sl-color-primary-600, #2563eb);
      text-decoration: none;
    }

    .md-content a:hover {
      text-decoration: underline;
    }

    .md-content code {
      font-family: var(--scion-font-mono, 'SF Mono', 'Fira Code', monospace);
      font-size: 0.8125em;
      background: var(--scion-bg-subtle, #f1f5f9);
      padding: 0.1em 0.3em;
      border-radius: var(--scion-radius-sm);
      border: 1px solid var(--scion-border, #e2e8f0);
    }

    .md-content pre {
      position: relative;
      background: var(--scion-bg-subtle, #f1f5f9);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: calc(var(--scion-radius) * 0.75);
      padding: 0.75rem;
      overflow-x: auto;
      margin: 0.5em 0;
    }

    /* Frame around a plain markdown <pre> with an injected .copy-btn: keeps
       <pre> at full width as the horizontal scroller (for mobile swipe/pinch
       gestures) while reserving top clearance so line 1 starts below the
       top-right Copy button and never runs underneath it, even on 320px screens
       or while scrolled horizontally. */
    .md-content .md-pre-wrap {
      position: relative;
      background: var(--scion-bg-subtle);
      border: 1px solid var(--scion-border);
      border-radius: calc(var(--scion-radius) * 0.75);
      padding-top: calc(var(--chat-fs-sm, 0.875rem) * 1.35 + 0.75rem);
      margin: 0.5em 0;
    }

    .md-content .md-pre-wrap > pre {
      position: static;
      background: none;
      border: none;
      border-radius: 0;
      margin: 0;
      padding: 0.375rem 0.75rem 0.75rem;
      overflow-x: auto;
    }

    .md-content pre code {
      background: none;
      border: none;
      padding: 0;
      font-size: var(--chat-fs-md);
    }

    /* Syntax-highlighted code blocks (#1049) */
    .code-block-editor {
      display: block;
      margin: 0.5em 0;
      max-height: 400px;
      overflow: auto;
      border: 1px solid var(--scion-border);
      border-radius: calc(var(--scion-radius) * 0.75);
    }

    /* Shell fenced code block wrapper with Copy + Execute toolbar (§4.14) */
    .code-block {
      margin: 0.5em 0;
      border: 1px solid var(--scion-border);
      border-radius: calc(var(--scion-radius) * 0.75);
      overflow: hidden;
      background: var(--scion-bg);
    }

    .code-block .code-block-editor {
      margin: 0;
      border: none;
      border-radius: 0;
    }

    .code-block-toolbar {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.5rem;
      padding: 0.25rem 0.5rem;
      background: var(--scion-bg-subtle);
      border-bottom: 1px solid var(--scion-border);
      font-size: var(--chat-fs-sm, 0.8125rem);
      color: var(--scion-text-muted);
    }

    .code-block-lang {
      font-family: var(--scion-font-mono);
      font-size: 0.75rem;
      color: var(--scion-text-muted);
    }

    .code-block-actions {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      flex-wrap: wrap;
    }

    .code-block-copy-btn,
    .code-block-execute-btn {
      padding: 0.125rem 0.5rem;
      font-size: var(--chat-fs-sm, 0.8125rem);
      font-family: inherit;
      line-height: var(--chat-lh-tight);
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-sm);
      background: var(--scion-surface);
      color: var(--scion-text);
      cursor: pointer;
    }

    .code-block-copy-btn:hover,
    .code-block-execute-btn:hover:not(:disabled) {
      background: var(--scion-bg-subtle);
    }

    .code-block-execute-btn {
      border-color: var(--scion-primary);
      color: var(--scion-primary);
      font-weight: 600;
    }

    .code-block-execute-btn:disabled {
      opacity: 0.55;
      cursor: not-allowed;
      border-color: var(--scion-border);
      color: var(--scion-text-muted);
    }

    .code-block-setup-link {
      font-size: 0.75rem;
      color: var(--scion-primary);
      text-decoration: none;
      font-weight: 500;
    }

    .code-block-setup-link:hover {
      text-decoration: underline;
    }

    .code-block-run-chip {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      padding: 0.1rem 0.45rem;
      border-radius: var(--scion-radius-sm);
      font-size: 0.75rem;
      font-weight: 600;
      text-decoration: none;
      background: var(--scion-badge-neutral-bg);
      color: var(--scion-badge-neutral-text);
    }

    .code-block-run-chip:hover {
      text-decoration: underline;
    }

    .code-block-run-chip.success {
      color: var(--scion-status-success);
    }

    .code-block-run-chip.danger {
      background: var(--scion-error-bg);
      color: var(--scion-error-text);
    }

    .code-block-run-chip.warning {
      background: var(--scion-warning-bg);
      color: var(--scion-warning-text);
    }

    .code-block-run-chip.info {
      color: var(--scion-primary);
    }

    .copy-btn {
      position: absolute;
      top: 0.375rem;
      right: 0.375rem;
      padding: 0.125rem 0.5rem;
      font-size: var(--chat-fs-sm);
      font-family: inherit;
      line-height: var(--chat-lh-tight);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius-sm);
      background: var(--scion-bg-subtle, #f1f5f9);
      color: var(--scion-text-muted, #64748b);
      cursor: pointer;
      opacity: 0.6;
      transition: opacity 0.15s;
    }

    .copy-btn:hover {
      opacity: 1;
    }

    .md-content ul,
    .md-content ol {
      margin: 0.25em 0 0.5em;
      padding-left: 1.25em;
    }

    .md-content li {
      margin-bottom: 0.125em;
    }

    .md-content blockquote {
      border-left: 3px solid var(--scion-border, #e2e8f0);
      margin: 0.5em 0;
      padding: 0.25em 0.75em;
      color: var(--scion-text-muted, #64748b);
    }

    .md-content blockquote p:last-child {
      margin-bottom: 0;
    }

    /* @mention pills */
    .md-content .mention {
      background: color-mix(in srgb, var(--scion-primary, #3b82f6) 10%, transparent);
      color: var(--scion-primary, #60a5fa);
      padding: 0 4px;
      border-radius: calc(var(--scion-radius-sm) * 0.75);
      font-weight: 500;
    }

    .md-content .mention.clickable {
      cursor: pointer;
    }

    .md-content .mention.clickable:hover {
      background: color-mix(in srgb, var(--scion-primary, #3b82f6) 18%, transparent);
      text-decoration: underline;
    }

    .md-content .mention.clickable:focus {
      outline: none;
    }

    .md-content .mention.clickable:focus-visible {
      outline: 2px solid var(--scion-primary, #3b82f6);
      outline-offset: 1px;
    }

    /* A wide table scrolls sideways inside its own box rather than
       squashing its columns or widening the message. The wrapper is added
       after render (wrapTables) so the table keeps its table semantics. */
    .md-table-scroll {
      max-width: 100%;
      overflow-x: auto;
      margin: 0.5em 0;
    }

    .md-content table {
      border-collapse: collapse;
      min-width: 100%;
      font-size: var(--chat-fs-md);
    }

    .md-table-scroll:focus-visible {
      outline: 2px solid var(--scion-primary, #3b82f6);
      outline-offset: 2px;
    }

    .md-table-scroll > table {
      margin: 0;
    }

    .md-content th,
    .md-content td {
      border: 1px solid var(--scion-border, #e2e8f0);
      padding: 0.375em 0.5em;
      text-align: left;
    }

    /* On a phone, columns keep a readable width and the wrapper scrolls
       past that; on wider screens tables size to their content as before. */
    @media (max-width: 768px) {
      .md-content th,
      .md-content td {
        min-width: 6em;
      }
    }

    .md-content th {
      background: var(--scion-bg-subtle, #f1f5f9);
      font-weight: 600;
    }

    /* Badges row */
    .badges {
      display: flex;
      gap: 0.25rem;
      margin-top: 0.25rem;
    }

    .badge {
      display: inline-block;
      padding: 0 0.375rem;
      border-radius: var(--scion-radius-sm);
      font-size: var(--chat-fs-xs);
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.03em;
      line-height: var(--chat-lh-tight);
    }

    .badge-urgent {
      background: var(--scion-danger-50, #fef2f2);
      color: var(--scion-danger-700, #b91c1c);
    }

    .badge-broadcast {
      background: var(--scion-warning-50, #fffbeb);
      color: var(--scion-warning-700, #b45309);
    }

    .badge-channel {
      background: var(--scion-neutral-100, #f1f5f9);
      color: var(--scion-neutral-600, #475569);
    }

    /* Attachments */
    .attachments {
      display: flex;
      flex-wrap: wrap;
      gap: 0.375rem;
      margin-top: 0.375rem;
    }

    .attachment-chip {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      padding: 0.125rem 0.5rem;
      background: var(--scion-bg-subtle, #f1f5f9);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: calc(var(--scion-radius) * 0.75);
      font-size: var(--chat-fs-sm);
      color: var(--scion-text-muted, #64748b);
      cursor: default;
    }

    .attachment-chip sl-icon {
      font-size: var(--chat-fs-base);
    }

    /* W7: Inline image attachments */
    .attachment-images {
      display: flex;
      flex-wrap: wrap;
      gap: 0.5rem;
      margin-top: 0.375rem;
    }

    /* Holds the thumbnail's hover toolbar over the image itself. */
    .image-preview-wrapper {
      position: relative;
      display: inline-flex;
      max-width: 100%;
      min-width: 0;
    }

    .image-actions {
      position: absolute;
      top: 0.25rem;
      right: 0.25rem;
      display: flex;
      gap: 0.125rem;
      padding: 0.0625rem;
      border-radius: calc(var(--scion-radius) * 0.75);
      background: rgba(15, 23, 42, 0.65);
      opacity: 0;
      transition: opacity 0.15s ease;
    }

    /* Keyboard users reach the toolbar by tab, which never fires hover. */
    .image-preview-wrapper:hover .image-actions,
    .image-preview-wrapper:focus-within .image-actions {
      opacity: 1;
    }

    /* A touch screen has no hover state to reveal the toolbar with. */
    @media (hover: none) {
      .image-actions {
        opacity: 1;
      }
    }

    .image-actions sl-icon-button::part(base) {
      padding: 0.25rem;
      font-size: var(--chat-fs-lg);
      color: #ffffff;
    }

    .image-actions sl-icon-button::part(base):hover {
      color: var(--scion-neutral-200, #e2e8f0);
    }

    /* The image is the button: no chrome of its own, just a focus ring. */
    .image-expand {
      display: inline-flex;
      max-width: 100%;
      min-width: 0;
      padding: 0;
      border: none;
      background: none;
      cursor: pointer;
      border-radius: var(--scion-radius);
    }

    .image-expand:focus-visible {
      outline: 2px solid var(--scion-primary-600, #2563eb);
      outline-offset: 2px;
    }

    /* The thumbnail box comes from imageThumbStyle(): its width and aspect
       ratio are set before the image loads and kept after, so a late load
       doesn't shift the thread; an image of another shape is letterboxed
       inside it. The box never runs past the bubble on a narrow screen. */
    .attachment-image {
      display: block;
      max-width: 100%;
      height: auto;
      box-sizing: border-box;
      border-radius: var(--scion-radius);
      border: 1px solid var(--scion-border, #e2e8f0);
      cursor: pointer;
      object-fit: contain;
      background: var(--scion-bg-subtle, #f1f5f9);
      transition: opacity 0.2s ease;
    }

    .attachment-image:hover {
      opacity: 0.85;
    }

    /* W7: Download chips for non-image files */
    .artifact-chips {
      display: flex;
      flex-wrap: wrap;
      gap: 0.375rem;
      margin-top: 0.375rem;
    }

    .artifact-chip {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      max-width: 100%;
      padding: 0.25rem 0.625rem;
      background: var(--scion-surface, #fff);
      border: 1px solid var(--scion-border, #cbd5e1);
      border-radius: var(--scion-radius);
      font: inherit;
      font-size: var(--chat-fs-sm);
      color: var(--scion-text, #0f172a);
      cursor: pointer;
    }

    .artifact-chip:hover,
    .artifact-chip:focus-visible {
      border-color: var(--sl-color-primary-500, #3b82f6);
      background: var(--sl-color-primary-50, #eff6ff);
    }

    .artifact-chip sl-icon {
      flex: none;
      font-size: var(--chat-fs-base);
    }

    .artifact-chip .artifact-title {
      font-weight: 600;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .artifact-chip .artifact-meta {
      flex: none;
      color: var(--scion-text-muted, #64748b);
    }

    .artifact-chip.unavailable {
      background: var(--scion-bg-subtle, #f1f5f9);
      border-style: dashed;
      color: var(--scion-text-muted, #64748b);
    }

    .download-chip {
      display: inline-flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.375rem 0.625rem;
      background: var(--scion-bg-subtle, #f1f5f9);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius);
      font-size: var(--chat-fs-base);
      color: var(--scion-text, #1e293b);
      cursor: pointer;
      text-decoration: none;
      transition: background 0.15s ease;
    }

    .download-chip:hover {
      background: var(--scion-border, #e2e8f0);
    }

    .download-chip sl-icon {
      font-size: var(--chat-fs-lg);
      color: var(--scion-primary, #3b82f6);
    }

    .download-chip .file-name {
      font-weight: 500;
      max-width: 200px;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .download-chip .file-size {
      color: var(--scion-text-muted, #64748b);
      font-size: var(--chat-fs-sm);
    }

    .download-chip-wrap {
      display: inline-flex;
      align-items: center;
      gap: 0.125rem;
    }

    .attachment-menu-trigger::part(base) {
      padding: 0.25rem;
      font-size: var(--chat-fs-base);
      color: var(--scion-text-muted);
    }

    /* Inline code/text previews for non-image attachments */
    .attachment-preview {
      margin-top: 0.375rem;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: var(--scion-radius);
      overflow: hidden;
      background: var(--scion-surface, #ffffff);
    }

    .preview-header {
      display: flex;
      align-items: center;
      gap: 0.375rem;
      padding: 0.125rem 0.25rem 0.125rem 0.5rem;
      background: var(--scion-bg-subtle, #f1f5f9);
      border-bottom: 1px solid var(--scion-border, #e2e8f0);
    }

    .preview-filename {
      flex: 1;
      min-width: 0;
      font-family: var(--scion-font-mono, 'SF Mono', 'Fira Code', monospace);
      font-size: var(--chat-fs-base);
      color: var(--scion-text, #1e293b);
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    .preview-size {
      font-size: var(--chat-fs-sm);
      color: var(--scion-text-muted, #64748b);
      white-space: nowrap;
    }

    .preview-actions {
      display: flex;
      gap: 0.125rem;
    }

    .preview-actions sl-icon-button::part(base) {
      padding: 0.25rem;
      font-size: var(--chat-fs-lg);
      color: var(--scion-text-muted, #64748b);
    }

    /* Markdown preview body — let the component fill the card. */
    .md-preview-body {
      padding: 0;
      --scion-border: transparent;
      --scion-radius: 0;
    }

    .md-preview-body scion-markdown-preview {
      --scion-radius: 0;
    }

    .md-preview-body scion-markdown-preview::part(container) {
      border: none;
      border-radius: 0;
      max-height: 200px;
    }

    /*
     * The card already draws a frame, so the editor's own border is hidden by
     * blanking the custom property it reads.
     */
    .preview-body {
      position: relative;
      max-height: 200px;
      overflow: hidden;
      --scion-border: transparent;
      --scion-radius: 0;
    }

    /* Fade the clipped edge so it reads as "there is more below". */
    .preview-body.clipped::after {
      content: '';
      position: absolute;
      inset: auto 0 0 0;
      height: 2.5rem;
      background: linear-gradient(transparent, var(--scion-surface, #ffffff));
      pointer-events: none;
    }

    .preview-placeholder {
      display: flex;
      align-items: center;
      gap: 0.5rem;
      padding: 0.75rem;
      font-size: var(--chat-fs-base);
      color: var(--scion-text-muted, #64748b);
    }

    .preview-placeholder sl-spinner {
      font-size: var(--chat-fs-lg);
    }

    .preview-placeholder.error {
      color: var(--scion-danger-600, #dc2626);
    }

    /* Verbose (recessed) rendering — no bubble, muted text, small label */
    .message-wrapper.verbose .bubble-content {
      background: none;
      padding: 0.25rem 0.75rem;
      border-radius: 0;
      color: var(--scion-text-muted, #64748b);
      font-size: var(--chat-fs-md);
      font-style: italic;
    }

    .verbose-label {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      font-size: var(--chat-fs-xs);
      font-weight: 500;
      color: var(--scion-text-muted, #94a3b8);
      text-transform: uppercase;
      letter-spacing: 0.04em;
      margin-bottom: 0.125rem;
    }

    .verbose-label sl-icon {
      font-size: var(--chat-fs-sm);
    }

    /* Full/trace rendering — collapsed details block */
    .trace-block {
      padding: 0.125rem 1rem;
    }

    .trace-block details {
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: calc(var(--scion-radius) * 0.75);
      background: var(--scion-bg-subtle, #f8fafc);
      max-width: min(80%, 700px);
    }

    .trace-block summary {
      padding: 0.375rem 0.75rem;
      font-size: var(--chat-fs-sm);
      font-weight: 500;
      color: var(--scion-text-muted, #64748b);
      cursor: pointer;
      user-select: none;
      display: flex;
      align-items: center;
      gap: 0.375rem;
    }

    .trace-block summary sl-icon {
      font-size: var(--chat-fs-base);
    }

    .trace-content {
      padding: 0.5rem 0.75rem;
      font-size: var(--chat-fs-base);
      color: var(--scion-text-muted, #64748b);
      border-top: 1px solid var(--scion-border, #e2e8f0);
      white-space: pre-wrap;
      font-family: var(--scion-font-mono, 'SF Mono', 'Fira Code', monospace);
      max-height: 300px;
      overflow-y: auto;
    }

    /* Delivery state indicators */
    .delivery-state {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      margin-top: 0.125rem;
      font-size: var(--chat-fs-xs);
      color: var(--scion-text-muted, #94a3b8);
    }

    .delivery-state sl-icon {
      font-size: var(--chat-fs-sm);
    }

    .delivery-state.pending sl-icon {
      color: var(--scion-text-muted, #94a3b8);
    }

    .delivery-state.dispatched sl-icon,
    .delivery-state.delivered sl-icon {
      color: var(--scion-success-500, #22c55e);
    }

    .delivery-state.seen sl-icon {
      color: var(--scion-primary-500, #3b82f6);
    }

    .delivery-state.failed {
      color: var(--scion-danger-600, #dc2626);
    }

    .delivery-state.failed sl-icon {
      color: var(--scion-danger-600, #dc2626);
    }

    /* F5 (p2a-r2 review): deferred (design agent-reincarnate §3.7) —
       distinct from failed (not an error) and from pending (not a normal
       in-flight send); a warning-toned, not danger-toned, indicator. */
    .delivery-state.deferred {
      color: var(--scion-warning-600, #d97706);
    }

    .delivery-state.deferred sl-icon {
      color: var(--scion-warning-600, #d97706);
    }

    .delivery-state.no-recipient {
      color: var(--scion-warning-600, #d97706);
    }

    .delivery-state.no-recipient sl-icon {
      color: var(--scion-warning-600, #d97706);
    }

    .delivery-state.no-recipient-subtle {
      color: var(--scion-text-muted);
      cursor: default;
    }

    .delivery-state.no-recipient-subtle sl-icon {
      color: var(--scion-text-muted);
    }

    .delivery-state.partial {
      color: var(--scion-warning-600, #d97706);
    }

    .delivery-state.partial sl-icon {
      color: var(--scion-warning-600, #d97706);
    }

    .delivery-state.interrupt-downgraded {
      color: var(--scion-warning-600);
    }

    .delivery-state.interrupt-downgraded sl-icon {
      color: var(--scion-warning-600);
    }

    .delivery-state-row {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.5rem;
    }

    /* ---- Phase-3: Reply preview quote block ---- */
    .reply-preview {
      display: flex;
      align-items: flex-start;
      gap: 0.375rem;
      padding: 0.25rem 0.5rem;
      margin-bottom: 0.25rem;
      border-left: 3px solid var(--scion-primary-400, #60a5fa);
      background: var(--scion-bg, #f8fafc);
      border-radius: 0 var(--scion-radius-sm) var(--scion-radius-sm) 0;
      cursor: pointer;
      font-size: var(--chat-fs-base);
      color: var(--scion-text-muted, #64748b);
      max-width: 100%;
      overflow: hidden;
    }

    .reply-preview:hover {
      background: var(--scion-bg-subtle, #f1f5f9);
    }

    .reply-preview.unavailable {
      cursor: default;
      border-left-color: var(--scion-border, #e2e8f0);
      color: var(--scion-neutral-400, #94a3b8);
      font-style: italic;
    }

    .reply-preview.unavailable:hover {
      background: var(--scion-bg, #f8fafc);
    }

    /* primary-600 in the light theme and primary-300 in the dark one, so the
       name keeps AA contrast on the reply background in both. */
    .reply-preview .reply-sender {
      font-weight: 600;
      color: var(--scion-primary-hover, #2563eb);
      white-space: nowrap;
    }

    .reply-preview .reply-sender.deleted {
      color: var(--scion-text-muted, #64748b);
      opacity: 0.75;
    }

    .reply-preview .reply-content {
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }

    /* ---- Phase-3: Deleted message ---- */
    .deleted-message {
      font-style: italic;
      color: var(--scion-neutral-400, #94a3b8);
    }

    /* ---- More actions button: the keyboard entry to the message menu ----
       Always visible: bare dots in the upper-right corner inside the text
       bubble. The bubble reserves a right-hand column for them, so they
       never sit over the message text. An attachment-only message has no
       text bubble: its bubble reserves the same column beside the
       attachments. */
    .bubble-content.has-actions,
    .bubble.actions-corner {
      position: relative;
      padding-right: 2rem;
    }

    /* Bubbles float the three-dot menu into the top-right corner so text
       wraps around it on the first 1-2 lines and then runs to the right edge. */
    .bubble-content.has-actions:not(.no-wrap-actions) {
      padding-right: 0.75rem;
    }

    .bubble-content.has-actions:not(.no-wrap-actions) > .msg-actions {
      position: relative;
      top: auto;
      right: auto;
      float: right;
      margin: -0.25rem -0.5rem 0.125rem 0.25rem;
      z-index: 1;
    }

    .bubble-content.has-actions:not(.no-wrap-actions)::after {
      content: '';
      display: block;
      clear: both;
    }

    /* Keep single-paragraph and plain-text bodies in the same inline
       formatting context as the floated .msg-actions button so shrink-to-fit
       (max-content) sizing includes the button's width instead of wrapping or
       dropping short messages beside it. */
    .bubble-content.has-actions:not(.no-wrap-actions) > .plain-text,
    .bubble-content.has-actions:not(.no-wrap-actions) > .md-content:has(> p:only-child),
    .bubble-content.has-actions:not(.no-wrap-actions) > .md-content > p:only-child {
      display: inline;
    }

    .msg-actions {
      position: absolute;
      top: 0.25rem;
      right: 0.25rem;
      display: inline-flex;
      align-items: center;
      justify-content: center;
      /* The touch target; the glyph inside is smaller. */
      width: 1.5rem;
      height: 1.5rem;
      padding: 0;
      border: none;
      border-radius: var(--scion-radius-sm);
      background: none;
      color: var(--scion-text-muted, #64748b);
      font-size: 0.875rem;
      line-height: 1;
      cursor: pointer;
    }

    /* The reserved column counts toward the bubble's max-width, so an
       attachment-only bubble is no wider than its text neighbours. */
    .bubble.actions-corner {
      box-sizing: border-box;
    }

    .bubble.actions-corner > .msg-actions {
      top: 0;
    }

    @media (hover: hover) {
      .msg-actions:hover {
        color: var(--scion-text, #1e293b);
      }
    }

    .msg-actions:focus {
      outline: none;
    }

    .msg-actions:focus-visible {
      outline: 2px solid var(--scion-primary, #3b82f6);
      outline-offset: 0;
    }

    /* ---- Reactions chip row and emoji picker ---- */
    .reactions {
      display: flex;
      flex-wrap: wrap;
      align-items: center;
      gap: 0.25rem;
      margin-top: 0.375rem;
    }

    .message-wrapper.from-user .reactions {
      justify-content: flex-end;
    }

    .reaction-chip {
      display: inline-flex;
      align-items: center;
      gap: 0.25rem;
      min-height: 1.5rem;
      padding: 0.125rem 0.5rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius-full);
      background: var(--scion-surface);
      color: var(--scion-text-secondary);
      font-family: inherit;
      font-size: var(--chat-fs-xs);
      line-height: 1.2;
      cursor: pointer;
    }

    .reaction-chip.mine {
      border-color: var(--scion-primary);
      background: var(--scion-primary-tint);
      color: var(--scion-badge-primary-text);
      font-weight: 600;
    }

    @media (hover: hover) {
      .reaction-chip:not(:disabled):hover {
        border-color: var(--scion-border-hover);
        background: var(--scion-bg-subtle);
      }

      .reaction-chip.mine:not(:disabled):hover {
        border-color: var(--scion-primary-hover);
        background: var(--scion-badge-primary-bg);
      }
    }

    .reaction-chip:disabled {
      cursor: not-allowed;
      opacity: 0.65;
    }

    .reaction-chip:focus-visible {
      outline: 2px solid var(--scion-primary);
      outline-offset: 1px;
    }

    .reaction-emoji {
      font-size: 0.875rem;
      line-height: 1;
    }

    .reaction-count {
      font-variant-numeric: tabular-nums;
    }

    .reaction-add-chip {
      padding: 0.125rem 0.4375rem;
      color: var(--scion-text-muted);
    }

    sl-popup::part(popup) {
      z-index: 30;
    }

    .reaction-picker {
      display: flex;
      flex-direction: column;
      gap: 0.25rem;
      padding: 0.375rem;
      border: 1px solid var(--scion-border);
      border-radius: var(--scion-radius);
      background: var(--scion-surface-raised);
      box-shadow: var(--scion-shadow-md);
    }

    .reaction-picker-row {
      display: grid;
      grid-template-columns: repeat(4, 1fr);
      gap: 0.25rem;
    }

    .reaction-picker-cell {
      display: flex;
    }

    .reaction-picker-btn {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      width: 2rem;
      height: 2rem;
      padding: 0;
      border: 1px solid transparent;
      border-radius: var(--scion-radius-sm);
      background: transparent;
      font-size: 1.125rem;
      line-height: 1;
      cursor: pointer;
    }

    .reaction-picker-btn.mine {
      border-color: var(--scion-primary);
      background: var(--scion-primary-tint);
    }

    @media (hover: hover) {
      .reaction-picker-btn:hover {
        background: var(--scion-bg-subtle);
      }
    }

    .reaction-picker-btn:focus-visible {
      outline: 2px solid var(--scion-primary);
      outline-offset: 0;
    }

    /* The message whose action button has keyboard focus. */
    .message-wrapper.actions-focused .bubble-content {
      box-shadow: 0 0 0 2px var(--scion-primary, #3b82f6);
    }

    .actions-help {
      position: absolute;
      width: 1px;
      height: 1px;
      margin: -1px;
      overflow: hidden;
      clip: rect(0 0 0 0);
      white-space: nowrap;
    }

    /* ---- Starred indicator (shape plus accent, never colour alone) ---- */
    .star-indicator {
      display: inline-flex;
      align-items: center;
      color: var(--scion-warning-500, #d97706);
      font-size: var(--chat-fs-xs);
      margin-left: 0.25rem;
    }

    /* Renderings without a header (grouped and dense rows, user bubbles):
       the star sits in the gutter beside the bubble, level with its first
       line, so a starred row is no taller than its neighbours. */
    .star-meta {
      position: absolute;
      top: 0.5rem;
      right: calc(100% + 0.25rem);
      display: flex;
      line-height: 1;
    }

    .from-agent .star-meta {
      right: auto;
      left: calc(100% + 0.25rem);
    }

    .star-meta .star-indicator {
      margin-left: 0;
    }

    /* ---- Phase-3: Edited label ---- */
    .edited-label {
      font-size: var(--chat-fs-xs);
      color: var(--scion-neutral-400, #94a3b8);
      margin-left: 0.25rem;
    }

    /* ---- Entity deep links (#1059) ---- */
    .md-content .entity-link {
      color: var(--sl-color-primary-600, #2563eb);
      text-decoration: none;
      border-bottom: 1px dotted var(--sl-color-primary-400, #60a5fa);
    }

    .md-content .entity-link:hover {
      text-decoration: underline;
      color: var(--sl-color-primary-700, #1d4ed8);
    }

    /* ---- Clickable file-path links (#1148) ---- */
    .md-content .path-link {
      color: var(--sl-color-primary-600, #2563eb);
      cursor: pointer;
      text-decoration: underline;
      text-decoration-style: dotted;
    }

    .md-content .path-link:hover {
      text-decoration-style: solid;
    }

    .md-content .path-image {
      cursor: pointer;
      max-width: 100%;
    }

    /* ---- Rich output: diff blocks (#1060) ---- */
    .diff-block {
      font-family: var(--scion-font-mono, 'SF Mono', 'Fira Code', monospace);
      font-size: var(--chat-fs-md);
      line-height: 1.5;
      background: var(--scion-bg-subtle, #f1f5f9);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: calc(var(--scion-radius) * 0.75);
      padding: 0.75rem;
      overflow-x: auto;
      margin: 0.5em 0;
    }

    .diff-block .diff-line {
      display: block;
      white-space: pre;
    }

    .diff-block .diff-add {
      background: color-mix(in srgb, var(--scion-status-success, #22c55e) 15%, transparent);
      color: var(--scion-success-700, #15803d);
    }

    .diff-block .diff-remove {
      background: color-mix(in srgb, var(--scion-status-danger, #ef4444) 15%, transparent);
      color: var(--scion-danger-700, #b91c1c);
    }

    .diff-block .diff-hunk {
      background: color-mix(in srgb, var(--scion-primary, #3b82f6) 10%, transparent);
      color: var(--scion-primary-600, #2563eb);
      font-weight: 500;
    }

    /* ---- Rich output: collapsible blocks (#1060) ---- */
    .collapsible-block {
      position: relative;
      margin: 0.5em 0;
    }

    .collapsible-block.collapsed .collapsible-content {
      max-height: calc(10 * 1.5em + 1.5rem);
      overflow: hidden;
    }

    .collapsible-block.collapsed .collapsible-content::after {
      content: '';
      position: absolute;
      bottom: 0;
      left: 0;
      right: 0;
      height: 2rem;
      background: linear-gradient(transparent, var(--scion-bg-subtle, #f1f5f9));
      pointer-events: none;
    }

    .collapsible-toggle {
      display: block;
      width: 100%;
      padding: 0.25rem 0.75rem;
      border: 1px solid var(--scion-border, #e2e8f0);
      border-top: none;
      border-radius: 0 0 calc(var(--scion-radius) * 0.75) calc(var(--scion-radius) * 0.75);
      background: var(--scion-bg-subtle, #f1f5f9);
      color: var(--sl-color-primary-600, #2563eb);
      font-size: var(--chat-fs-base);
      font-family: inherit;
      cursor: pointer;
      text-align: center;
    }

    .collapsible-toggle:hover {
      background: var(--scion-border, #e2e8f0);
    }

    /* ---- Rich output: test results (#1060) ---- */
    .test-results {
      font-family: var(--scion-font-mono, 'SF Mono', 'Fira Code', monospace);
      font-size: var(--chat-fs-md);
      line-height: 1.5;
      background: var(--scion-bg-subtle, #f1f5f9);
      border: 1px solid var(--scion-border, #e2e8f0);
      border-radius: calc(var(--scion-radius) * 0.75);
      padding: 0.75rem;
      overflow-x: auto;
      margin: 0.5em 0;
    }

    .test-results .test-line {
      display: block;
      white-space: pre;
    }

    .test-results .test-pass {
      color: var(--scion-success-700, #15803d);
    }

    .test-results .test-fail {
      color: var(--scion-danger-700, #b91c1c);
      font-weight: 600;
    }

    .test-results .test-summary {
      font-weight: 600;
      margin-top: 0.25em;
      padding-top: 0.25em;
      border-top: 1px solid var(--scion-border, #e2e8f0);
    }

    /* The 70%-of-row cap reads as wasted space on a phone. Removing it
       (rather than raising it) lets the bubble grow to whatever the flex
       layout actually has left beside the avatar: .bubble is a flex child
       of .message-wrapper alongside the fixed-width avatar and its gap, so
       it is already bounded by the space those leave, with no separate
       max-width needed to keep it off the avatar's column. */
    @media (max-width: 768px) {
      .bubble {
        max-width: none;
      }

      .message-wrapper.from-agent .bubble {
        max-width: 100%;
      }

      .message-wrapper {
        padding-left: 0.5rem;
        padding-right: 0.5rem;
      }

      .decision-response-row,
      .secret-response-row {
        padding-left: 0.5rem;
        padding-right: 0.5rem;
      }

      .decision-response-row.other,
      .secret-response-row.other {
        padding-left: 3rem;
      }

      .bubble-content {
        padding: 0.625rem 0.75rem;
      }
    }
  `;

  /** Selection coverage captured at context-menu press start (`pointerdown`). */
  private _contextPress: { target: Node; covered: boolean; at: number } | null = null;

  private readonly boundRecordContextPress: EventListener = (e: Event): void => {
    this.recordContextPress(e);
  };

  private readonly boundHostContextPress: EventListener = (e: Event): void => {
    if (e.composedPath()[0] === this) {
      this.recordContextPress(e);
    }
  };

  /** Loaded secret-request card metadata/rows for `messageType === 'secret-request'`. */
  @state()
  private secretRequestCard: SecretRequestCardResponse | null = null;

  @state()
  private secretRequestLoading = false;

  @state()
  private secretRequestError = '';

  @state()
  private secretRequestErrorStatus = 0;

  private secretRequestAbort: AbortController | null = null;
  private secretRequestLoadedMsgId = '';

  /** Loaded command-request detail for `messageType === 'command-request'`. */
  @state()
  private commandRequestDetail: CommandRequestDetailResponse | null = null;

  @state()
  private commandRequestLoading = false;

  @state()
  private commandRequestError = '';

  @state()
  private commandRequestErrorStatus = 0;

  private commandRequestAbort: AbortController | null = null;
  private commandRequestLoadedMsgId = '';
  private renderedChatReactions = false;

  private readonly handleFeatureFlagsChanged = (): void => {
    const codeSpans = codeSpanMentionsEnabled();
    const reactionsOn = chatReactionsEnabled();
    const cardMode =
      this.showsDecisionCard || this.showsSecretRequestCard || this.showsCommandRequestCard;
    this.syncSecretRequestCard();
    this.syncCommandRequestCard();
    if (codeSpans !== this.renderedCodeSpanMentions || cardMode !== this.renderedCardMode) {
      this.renderedCodeSpanMentions = codeSpans;
      this.renderedCardMode = cardMode;
      this.renderedKnownMentionSlugsKey = relevantKnownMentionSlugsKey(
        this.displayBody,
        this.effectiveKnownMentionSlugs()
      );
      void this.renderContent();
    }
    this.refreshAllShellBlockToolbars();
    if (reactionsOn !== this.renderedChatReactions) {
      this.renderedChatReactions = reactionsOn;
      if (!reactionsOn) this.closeReactionPicker(false);
      this.requestUpdate();
    } else if (
      this.messageType === 'secret-request' ||
      this.messageType === 'secret-response' ||
      this.messageType === 'command-request'
    ) {
      this.requestUpdate();
    }
  };

  override connectedCallback(): void {
    super.connectedCallback();
    this.renderRoot.addEventListener('pointerdown', this.boundRecordContextPress, true);
    this.addEventListener('pointerdown', this.boundHostContextPress, true);
    window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.handleFeatureFlagsChanged);
    stateManager.addEventListener('message-action-updated', this.handleMarkdownRunSSEUpdate);
    this.renderedCardMode =
      this.showsDecisionCard || this.showsSecretRequestCard || this.showsCommandRequestCard;
    this.renderedCodeSpanMentions = codeSpanMentionsEnabled();
    this.renderedChatReactions = chatReactionsEnabled();
    this.renderedKnownUsersKey = knownUsersByEmailKey(this.effectiveKnownUsersByEmail());
    this.renderedKnownMentionSlugsKey = relevantKnownMentionSlugsKey(
      this.displayBody,
      this.effectiveKnownMentionSlugs()
    );
    this.syncSecretRequestCard();
    this.syncCommandRequestCard();
    void this.renderContent();
  }

  override disconnectedCallback(): void {
    super.disconnectedCallback();
    this.renderRoot.removeEventListener('pointerdown', this.boundRecordContextPress, true);
    this.removeEventListener('pointerdown', this.boundHostContextPress, true);
    this._contextPress = null;
    window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.handleFeatureFlagsChanged);
    stateManager.removeEventListener('message-action-updated', this.handleMarkdownRunSSEUpdate);
    this.mdWrappersByRowId.clear();
    this.secretRequestAbort?.abort();
    this.secretRequestAbort = null;
    this.secretRequestLoadedMsgId = '';
    this.commandRequestAbort?.abort();
    this.commandRequestAbort = null;
    this.commandRequestLoadedMsgId = '';
    this.previewObserver?.disconnect();
    this.previewObserver = null;
    this.observedPreviews = new WeakSet();
    this.closeReactionPicker(false);
  }

  private readonly handleMarkdownRunSSEUpdate = (e: Event): void => {
    if (this.mdWrappersByRowId.size === 0) return;
    const raw = (e as CustomEvent<Record<string, unknown>>).detail;
    const payload = ((raw?.data as Record<string, unknown> | undefined) ?? raw) as
      | CommandRequestUpdatedEvent
      | undefined;
    const view = payload?.command_request;
    if (!view || !view.rowId) return;
    const wrapper = this.mdWrappersByRowId.get(view.rowId);
    if (!wrapper) return;
    const prev = this.mdBlockRunsByWrapper.get(wrapper);
    const mergedReq = prev ? newerCommandRequestView(prev.request, view) : view;
    const mergedRun = mergedReq.run ?? prev?.run;
    if (mergedRun) {
      this.mdBlockRunsByWrapper.set(wrapper, { request: mergedReq, run: mergedRun });
      this.refreshShellBlockToolbar(wrapper);
    }
  };

  private recordContextPress(e: Event): void {
    // Only record presses that can initiate a context menu: secondary button,
    // macOS Ctrl+click, or touch long-press. Plain primary-button presses
    // start drag-selections and clear any earlier press snapshot without
    // masking the selection the drag creates.
    const pe = e as Partial<PointerEvent>;
    if (pe.button !== 2 && pe.pointerType !== 'touch' && !(pe.button === 0 && pe.ctrlKey)) {
      this._contextPress = null;
      return;
    }
    const origin = e.composedPath()[0];
    if (!(origin instanceof Node)) return;
    const mentionEl =
      (origin instanceof Element ? origin : origin.parentElement)?.closest<HTMLElement>(
        '.mention[data-mention]'
      ) ?? null;
    const pressTarget = mentionEl ?? origin;
    this._contextPress = {
      target: pressTarget,
      covered: selectionCoversNode(pressTarget),
      at: Date.now(),
    };
  }

  private matchingContextPress(
    target: Node
  ): { target: Node; covered: boolean; at: number } | null {
    const press = this._contextPress;
    if (
      press &&
      Date.now() - press.at <= CONTEXT_PRESS_WINDOW_MS &&
      (press.target === target || target.contains(press.target))
    ) {
      return press;
    }
    return null;
  }

  /**
   * Whether `target` was covered by an active text selection when the
   * context-menu press started (ignoring any word selection the browser
   * creates between `pointerdown` and `contextmenu`, as on macOS and
   * Android). Falls back to live `selectionCoversNode(target)` when no
   * matching press was recorded (e.g. synthetic `contextmenu` events).
   */
  hasSelectionForContextMenu(target?: EventTarget | null): boolean {
    if (!(target instanceof Node)) return false;
    const press = this.matchingContextPress(target);
    return press ? press.covered : selectionCoversNode(target);
  }

  /**
   * Clear a selection that the browser created on `target` between
   * `pointerdown` and `contextmenu` (e.g. macOS right-click word selection
   * or touch long-press selection) once a custom menu opens. Pre-existing
   * selections (`press.covered === true`) and selections outside `target`
   * are preserved.
   */
  clearContextPressSelection(target?: EventTarget | null): void {
    if (!(target instanceof Node) || typeof window === 'undefined') return;
    const press = this.matchingContextPress(target);
    if (press && !press.covered && selectionCoversNode(target)) {
      window.getSelection()?.removeAllRanges();
    }
  }

  override willUpdate(changed: Map<string, unknown>): void {
    super.willUpdate(changed);
    if (changed.has('authorizingUserId')) {
      this.resolveAuthorizer();
    }
    if (changed.has('messageType') || changed.has('messageId') || changed.has('deletedAt')) {
      this.syncSecretRequestCard();
      this.syncCommandRequestCard();
    }
    if (
      (changed.has('deletedAt') && this.deletedAt) ||
      (changed.has('canReact') && !this.canReact)
    ) {
      this.closeReactionPicker(false);
    }
  }

  /**
   * Names the authorizing user: a cached user row at once, else the ID
   * until `resolveUser` answers (display name, else email, else the ID).
   */
  private resolveAuthorizer(): void {
    const id = this.authorizingUserId;
    if (!id) {
      this.authorizerName = '';
      return;
    }
    const cached = peekUser(id);
    this.authorizerName = cached ? userDisplayName(cached) : id;
    if (cached) return;
    void resolveUser(id).then((user) => {
      if (user && this.authorizingUserId === id) {
        this.authorizerName = userDisplayName(user);
      }
    });
  }

  private renderAuthorizedBy() {
    if (!this.authorizingUserId) return nothing;
    const name = this.authorizerName || this.authorizingUserId;
    const title = this.delegationGrantId ? `via delegation ${this.delegationGrantId}` : nothing;
    return html`<div class="authorized-by" title=${title}>authorized by ${name}</div>`;
  }

  override updated(changed: Map<string, unknown>): void {
    if (this._pendingReactionFocusFallback && changed.has('reactions')) {
      this._pendingReactionFocusFallback = false;
      if (!this.reactions?.items?.length) {
        const fallback = this.renderRoot?.querySelector<HTMLElement>('.msg-actions');
        fallback?.focus();
      }
    }
    const cardMode =
      this.showsDecisionCard || this.showsSecretRequestCard || this.showsCommandRequestCard;
    const codeSpans = codeSpanMentionsEnabled();
    const knownUsersKey = knownUsersByEmailKey(this.effectiveKnownUsersByEmail());
    const knownMentionSlugsKeyNow = relevantKnownMentionSlugsKey(
      this.displayBody,
      this.effectiveKnownMentionSlugs()
    );
    if (
      changed.has('body') ||
      changed.has('senderIsAgent') ||
      changed.has('decisionIntro') ||
      changed.has('secretRequestCard') ||
      changed.has('secretRequestError') ||
      changed.has('commandRequestDetail') ||
      (changed.has('projectId') &&
        (this.displayBody.includes('/scion-volumes/') ||
          this.displayBody.includes('/workspace/'))) ||
      knownUsersKey !== this.renderedKnownUsersKey ||
      codeSpans !== this.renderedCodeSpanMentions ||
      knownMentionSlugsKeyNow !== this.renderedKnownMentionSlugsKey ||
      cardMode !== this.renderedCardMode
    ) {
      this.renderedCardMode = cardMode;
      this.renderedCodeSpanMentions = codeSpans;
      this.renderedKnownUsersKey = knownUsersKey;
      this.renderedKnownMentionSlugsKey = knownMentionSlugsKeyNow;
      void this.renderContent();
    }
    if (changed.has('renderedContent')) {
      this.wrapTables();
      this.injectSyntaxHighlighting();
      this.injectDiffBlocks();
      this.injectCollapsibleBlocks();
      this.injectTestResults();
      this.injectCopyButtons();
    } else if (
      changed.has('execContainer') ||
      changed.has('isDirectConversation') ||
      changed.has('currentUserId') ||
      changed.has('timestamp') ||
      changed.has('senderIsAgent') ||
      changed.has('recipient') ||
      changed.has('recipientId') ||
      changed.has('members')
    ) {
      this.refreshAllShellBlockToolbars();
    }
    this.observePreviews();
  }

  /**
   * Watch each preview slice and fetch its content once it nears the viewport.
   * A long thread would otherwise download every attached file on load.
   * Without an IntersectionObserver (older engines, tests) the content is
   * fetched straight away.
   */
  private observePreviews(): void {
    const nodes = this.shadowRoot?.querySelectorAll<HTMLElement>('.attachment-preview[data-id]');
    if (!nodes || nodes.length === 0) return;

    if (typeof IntersectionObserver !== 'function') {
      nodes.forEach((node) => {
        const id = node.dataset.id;
        if (id) void this.loadPreview(id);
      });
      return;
    }

    if (!this.previewObserver) {
      this.previewObserver = new IntersectionObserver(
        (entries, observer) => {
          for (const entry of entries) {
            if (!entry.isIntersecting) continue;
            observer.unobserve(entry.target);
            const id = (entry.target as HTMLElement).dataset.id;
            if (id) void this.loadPreview(id);
          }
        },
        { rootMargin: '200px' }
      );
    }

    nodes.forEach((node) => {
      if (this.observedPreviews.has(node)) return;
      this.observedPreviews.add(node);
      this.previewObserver?.observe(node);
    });
  }

  /** Fetch one attachment's text, recording load state for the template. */
  private async loadPreview(id: string): Promise<void> {
    if (this.previews.has(id)) return;
    this.setPreview(id, { status: 'loading' });
    try {
      const text = await fetchAttachmentText(id);
      this.setPreview(id, { status: 'ready', text });
    } catch (err) {
      this.setPreview(id, {
        status: 'error',
        error: err instanceof Error ? err.message : 'Preview unavailable',
      });
    }
  }

  private setPreview(id: string, state: PreviewState): void {
    const next = new Map(this.previews);
    next.set(id, state);
    this.previews = next;
  }

  /** Give each rendered markdown table its own sideways scroller. */
  private wrapTables(): void {
    this.shadowRoot?.querySelectorAll('.md-content table').forEach((table) => {
      if (table.parentElement?.classList.contains('md-table-scroll')) return;
      const wrapper = document.createElement('div');
      wrapper.className = 'md-table-scroll';
      // A keyboard user must be able to reach and scroll a wide table, and
      // the scrolling region needs a name. Always focusable: whether it
      // overflows changes with the viewport (rotation, resizing).
      wrapper.tabIndex = 0;
      wrapper.setAttribute('role', 'region');
      const caption = table.querySelector('caption')?.textContent?.trim();
      wrapper.setAttribute('aria-label', caption || 'Table');
      table.replaceWith(wrapper);
      wrapper.appendChild(table);
    });
  }

  /** Inject copy buttons on all code blocks inside rendered markdown. */
  private injectCopyButtons(): void {
    /** A copy button that carries the timer that resets its label. */
    type CopyButton = HTMLButtonElement & { _copyTimer?: ReturnType<typeof setTimeout> };
    this.shadowRoot?.querySelectorAll('.md-content pre').forEach((pre) => {
      if (pre.parentElement?.classList.contains('md-pre-wrap')) return;
      const wrapper = document.createElement('div');
      wrapper.className = 'md-pre-wrap';
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'copy-btn';
      btn.textContent = 'Copy';
      btn.addEventListener('click', () => {
        const code = pre.querySelector('code')?.textContent ?? pre.textContent ?? '';
        void copyToClipboard(code).then((ok) => {
          if (!ok) {
            showCopyFailedToast();
            return;
          }
          btn.textContent = 'Copied!';
          const prev = (btn as CopyButton)._copyTimer;
          if (prev) clearTimeout(prev);
          (btn as CopyButton)._copyTimer = setTimeout(() => {
            if (!this.isConnected) return;
            btn.textContent = 'Copy';
          }, 1500);
        });
      });
      pre.replaceWith(wrapper);
      wrapper.appendChild(pre);
      wrapper.appendChild(btn);
    });
  }

  /**
   * Replace fenced code blocks that have a language class with
   * `<scion-code-editor readonly>` for syntax highlighting.
   *
   * `marked` produces `<pre><code class="language-typescript">` for
   * ` ```typescript ` blocks. We detect the class, extract the language,
   * and swap the `<pre>` with a readonly code editor.
   */
  private injectSyntaxHighlighting(): void {
    const pres = this.shadowRoot?.querySelectorAll('.md-content pre');
    if (!pres) return;

    pres.forEach((pre) => {
      // Skip if already replaced.
      if (pre.getAttribute('data-highlighted') === 'true') return;

      const codeEl = pre.querySelector('code');
      if (!codeEl) return;

      // Extract language from class="language-xxx" set by marked.
      const langClass = Array.from(codeEl.classList).find((c) => c.startsWith('language-'));
      if (!langClass) return; // No language tag — keep plain styling.

      const langTag = langClass.replace('language-', '').toLowerCase();
      const language = CODE_BLOCK_LANGUAGE_MAP[langTag];
      if (!language) return; // Unknown language — keep plain styling.

      const content = codeEl.textContent ?? '';
      const noExecute = codeEl.hasAttribute('data-no-execute');
      pre.setAttribute('data-highlighted', 'true');

      // Create a readonly code editor.
      const editor = document.createElement('scion-code-editor');
      editor.content = content;
      editor.language = language;
      editor.readonly = true;
      editor.classList.add('code-block-editor');

      // Shell fences (`bash`, `sh`, `shell`, `console`) are wrapped in
      // `<div class="code-block">` with a toolbar carrying Copy (restoring
      // Copy on shell fences) and Execute when eligible (design §4.14).
      // The raw script text is captured from the original `<code>` textContent
      // BEFORE replacement and kept on the wrapper, never re-read from the editor.
      if (SHELL_EXECUTE_LANGS.has(langTag)) {
        const wrapper = document.createElement('div');
        wrapper.className = 'code-block';
        wrapper.dataset.lang = langTag;
        wrapper.dataset.shellBlock = 'true';
        wrapper.dataset.rawScript = content;
        if (noExecute) {
          wrapper.dataset.noExecute = 'true';
        }
        // O1: mirror the hub's column-0 fence rule — blocks nested inside list
        // items or blockquotes will always be refused by the hub, so hide Execute.
        if (pre.closest('li, blockquote')) {
          wrapper.dataset.nestedBlock = 'true';
        }
        this.mdRawScripts.set(wrapper, content);

        const toolbar = document.createElement('div');
        toolbar.className = 'code-block-toolbar';
        wrapper.appendChild(toolbar);
        wrapper.appendChild(editor);

        this.refreshShellBlockToolbar(wrapper);
        pre.replaceWith(wrapper);
        return;
      }

      pre.replaceWith(editor);
    });
  }

  private refreshAllShellBlockToolbars(): void {
    const wrappers = this.shadowRoot?.querySelectorAll<HTMLElement>(
      '.md-content .code-block[data-shell-block="true"]'
    );
    if (!wrappers) return;
    wrappers.forEach((wrapper) => this.refreshShellBlockToolbar(wrapper));
  }

  private refreshShellBlockToolbar(wrapper: HTMLElement): void {
    const toolbar = wrapper.querySelector<HTMLElement>('.code-block-toolbar');
    if (!toolbar) return;

    const langTag = wrapper.dataset.lang ?? 'sh';
    const noExecute = wrapper.dataset.noExecute === 'true';
    const nestedInListOrQuote = wrapper.dataset.nestedBlock === 'true';
    const rawScript = this.mdRawScripts.get(wrapper) ?? wrapper.dataset.rawScript ?? '';

    toolbar.textContent = '';

    const langLabel = document.createElement('span');
    langLabel.className = 'code-block-lang';
    langLabel.textContent = langTag;
    toolbar.appendChild(langLabel);

    const actions = document.createElement('div');
    actions.className = 'code-block-actions';

    // Copy button is ALWAYS present on all shell fences (§4.14 / AC-F9).
    type CopyButton = HTMLButtonElement & { _copyTimer?: ReturnType<typeof setTimeout> };
    const copyBtn = document.createElement('button') as CopyButton;
    copyBtn.type = 'button';
    copyBtn.className = 'code-block-copy-btn';
    copyBtn.dataset.testid = 'code-block-copy-btn';
    copyBtn.textContent = 'Copy';
    copyBtn.addEventListener('click', () => {
      void copyToClipboard(rawScript).then((ok) => {
        if (!ok) {
          showCopyFailedToast();
          return;
        }
        copyBtn.textContent = 'Copied!';
        if (copyBtn._copyTimer) clearTimeout(copyBtn._copyTimer);
        copyBtn._copyTimer = setTimeout(() => {
          if (!this.isConnected) return;
          copyBtn.textContent = 'Copy';
        }, 1500);
      });
    });
    actions.appendChild(copyBtn);

    const existing = this.mdBlockRunsByWrapper.get(wrapper);
    if (existing) {
      const chip = document.createElement('a');
      const tone = markdownRunStatusTone(existing.run.status);
      chip.className = `code-block-run-chip ${tone}`;
      chip.href = `/command-requests/${encodeURIComponent(existing.request.rowId)}`;
      chip.dataset.testid = 'code-block-run-chip';
      const label = markdownRunStatusLabel(existing.run.status);
      const exitSuffix =
        existing.run.exitCode !== undefined && existing.run.exitCode !== null
          ? ` (exit ${existing.run.exitCode})`
          : '';
      chip.textContent = `${label}${exitSuffix}`;
      actions.appendChild(chip);
    } else {
      const execState = evaluateMarkdownBlockExecuteState({
        experimentEnabled: commandRequestsEnabled(),
        senderIsAgent: this.senderIsAgent,
        messageType: this.messageType,
        messageId: this.messageId,
        timestamp: this.timestamp,
        langTag,
        noExecute,
        nestedInListOrQuote,
        rawScript,
        isDirectConversation: this.isDirectConversation,
        currentUserId: this.currentUserId,
        recipient: this.recipient,
        recipientId: this.recipientId,
        body: this.body,
        members: this.members,
        execContainer: this.execContainer,
      });

      if (execState.mode === 'setup-link') {
        const link = document.createElement('a');
        link.className = 'code-block-setup-link';
        link.href = '/profile/settings';
        link.dataset.testid = 'code-block-setup-link';
        link.textContent = 'Set up an execution container';
        actions.appendChild(link);
      } else if (execState.mode === 'disabled') {
        const execBtn = document.createElement('button');
        execBtn.type = 'button';
        execBtn.className = 'code-block-execute-btn';
        execBtn.dataset.testid = 'code-block-execute-btn';
        execBtn.disabled = true;
        execBtn.title = execState.reason;
        execBtn.textContent = 'Execute';
        actions.appendChild(execBtn);
      } else if (execState.mode === 'enabled') {
        const execBtn = document.createElement('button');
        execBtn.type = 'button';
        execBtn.className = 'code-block-execute-btn';
        execBtn.dataset.testid = 'code-block-execute-btn';
        execBtn.textContent = 'Execute';
        execBtn.addEventListener('click', () =>
          this.openMarkdownExecuteDialog(wrapper, rawScript, langTag)
        );
        actions.appendChild(execBtn);
      }
    }

    toolbar.appendChild(actions);
  }

  private openMarkdownExecuteDialog(
    wrapper: HTMLElement,
    rawScript: string,
    langTag: string
  ): void {
    if (this.mdExecuteSubmitting) return;
    this.mdExecuteActiveWrapper = wrapper;
    this.mdExecuteScript = rawScript;
    this.mdExecuteLangTag = langTag.toLowerCase();
    this.mdExecuteError = '';
    this.mdExecuteIdempotencyKey = '';
    this.mdExecuteDialogOpen = true;
  }

  private closeMarkdownExecuteDialog(): void {
    if (this.mdExecuteSubmitting) return;
    this.mdExecuteDialogOpen = false;
    this.mdExecuteError = '';
  }

  private async handleMarkdownExecuteSubmit(
    e: CustomEvent<CommandConfirmSubmitDetail>
  ): Promise<void> {
    if (this.mdExecuteSubmitting || !this.messageId) return;
    const { commandSha256, shareOutput } = e.detail;
    if (!this.mdExecuteIdempotencyKey) {
      this.mdExecuteIdempotencyKey = generateCommandRequestIdempotencyKey();
    }

    this.mdExecuteSubmitting = true;
    this.mdExecuteError = '';

    const result = await createCommandRequestFromMessage({
      message_id: this.messageId,
      script: this.mdExecuteScript,
      command_sha256: commandSha256,
      share_output: shareOutput,
      idempotency_key: this.mdExecuteIdempotencyKey,
    });

    this.mdExecuteSubmitting = false;

    if (result.ok) {
      this.mdExecuteIdempotencyKey = '';
      this.mdExecuteDialogOpen = false;
      const wrapper = this.mdExecuteActiveWrapper;
      if (wrapper) {
        const merged: CommandRequestView = { ...result.request, run: result.run };
        this.mdBlockRunsByWrapper.set(wrapper, { request: merged, run: result.run });
        this.mdWrappersByRowId.set(result.request.rowId, wrapper);
        this.refreshShellBlockToolbar(wrapper);
      }
      return;
    }

    if (result.status === 409 && result.code === 'already_resolved' && result.details?.run) {
      this.mdExecuteIdempotencyKey = '';
      this.mdExecuteDialogOpen = false;
      const wrapper = this.mdExecuteActiveWrapper;
      if (wrapper && result.details.request) {
        this.mdBlockRunsByWrapper.set(wrapper, {
          request: result.details.request,
          run: result.details.run,
        });
        this.mdWrappersByRowId.set(result.details.request.rowId, wrapper);
        this.refreshShellBlockToolbar(wrapper);
      }
      return;
    }

    if (result.status === 409 || result.status === 422 || result.status === 403) {
      this.mdExecuteIdempotencyKey = '';
      this.mdExecuteError = mapCommandRequestConflictMessage(
        result.code,
        result.details,
        result.message
      );
      return;
    }

    this.mdExecuteError = result.message;
  }

  private renderMarkdownExecuteDialog(): TemplateResult | typeof nothing {
    if (!this.mdExecuteDialogOpen) return nothing;
    return html`<scion-command-confirm-dialog
      ?open=${this.mdExecuteDialogOpen}
      .script=${this.mdExecuteScript}
      .isConsoleFence=${this.mdExecuteLangTag === 'console'}
      workdir=""
      .timeoutS=${600}
      .execContainer=${this.execContainer}
      .shareOutputDefault=${false}
      ?submitting=${this.mdExecuteSubmitting}
      .errorMessage=${this.mdExecuteError}
      @command-confirm-close=${(): void => this.closeMarkdownExecuteDialog()}
      @command-confirm-submit=${(e: CustomEvent<CommandConfirmSubmitDetail>): void =>
        void this.handleMarkdownExecuteSubmit(e)}
    ></scion-command-confirm-dialog>`;
  }

  /**
   * Replace `<pre>` blocks whose content looks like a unified diff with a
   * colour-coded diff view. Lines starting with `+` are additions, `-` are
   * removals, and `@@` are hunk headers.
   */
  private injectDiffBlocks(): void {
    const pres = this.shadowRoot?.querySelectorAll('.md-content pre');
    if (!pres) return;

    pres.forEach((pre) => {
      if (pre.getAttribute('data-diff') === 'true') return;
      const codeEl = pre.querySelector('code');
      const text = (codeEl ?? pre).textContent ?? '';
      const lines = text.split('\n');

      // Heuristic: require a ---/+++ header pair or @@ hunk headers to
      // avoid false-positives on YAML lists, markdown checklists, and
      // code with @ decorators.
      const hasHeaders =
        lines.some((l) => l.startsWith('--- ')) && lines.some((l) => l.startsWith('+++ '));
      const hasHunks = lines.some((l) => l.startsWith('@@ '));
      const diffLineCount = lines.filter((l) => /^[-+@]/.test(l)).length;
      const looksLikeDiff = hasHeaders || (hasHunks && diffLineCount >= 3);
      if (!looksLikeDiff) return;

      pre.setAttribute('data-diff', 'true');

      const container = document.createElement('div');
      container.className = 'diff-block';

      for (const line of lines) {
        const span = document.createElement('span');
        span.className = 'diff-line';
        if (line.startsWith('@@')) {
          span.classList.add('diff-hunk');
        } else if (line.startsWith('+')) {
          span.classList.add('diff-add');
        } else if (line.startsWith('-')) {
          span.classList.add('diff-remove');
        }
        span.textContent = line;
        container.appendChild(span);
      }
      pre.replaceWith(container);
    });
  }

  /**
   * Wrap `<pre>` blocks that exceed 20 lines in a collapsible container that
   * shows only the first 10 lines by default with a "Show more" toggle.
   */
  private injectCollapsibleBlocks(): void {
    const pres = this.shadowRoot?.querySelectorAll('.md-content pre');
    if (!pres) return;

    pres.forEach((pre) => {
      if (pre.getAttribute('data-collapsible') === 'true') return;
      if (pre.closest('.collapsible-block') || pre.closest('.diff-block')) return;
      const codeEl = pre.querySelector('code');
      const text = (codeEl ?? pre).textContent ?? '';
      const lineCount = text.split('\n').length;

      if (lineCount <= 20) return;

      pre.setAttribute('data-collapsible', 'true');

      const wrapper = document.createElement('div');
      wrapper.className = 'collapsible-block collapsed';

      const contentWrapper = document.createElement('div');
      contentWrapper.className = 'collapsible-content';

      // Move the <pre> inside the content wrapper.
      pre.replaceWith(wrapper);
      contentWrapper.appendChild(pre);
      wrapper.appendChild(contentWrapper);

      const btn = document.createElement('button');
      btn.className = 'collapsible-toggle';
      const hiddenLines = lineCount - 10;
      btn.textContent = `Show more (${hiddenLines} lines)`;
      btn.addEventListener('click', () => {
        const isCollapsed = wrapper.classList.contains('collapsed');
        if (isCollapsed) {
          wrapper.classList.remove('collapsed');
          btn.textContent = 'Show less';
        } else {
          wrapper.classList.add('collapsed');
          btn.textContent = `Show more (${hiddenLines} lines)`;
        }
      });
      wrapper.appendChild(btn);
    });
  }

  /**
   * Detect Go/generic test output patterns in `<pre>` blocks and wrap them
   * in a colour-coded `.test-results` container.
   */
  private injectTestResults(): void {
    const pres = this.shadowRoot?.querySelectorAll('.md-content pre');
    if (!pres) return;

    pres.forEach((pre) => {
      if (pre.getAttribute('data-test-results') === 'true') return;
      if (pre.closest('.collapsible-block') || pre.closest('.diff-block')) return;
      const codeEl = pre.querySelector('code');
      const text = (codeEl ?? pre).textContent ?? '';
      const lines = text.split('\n');

      // Heuristic: test output if it contains PASS/FAIL/ok lines that look
      // like Go test output or a generic "Tests:" summary line.
      const testIndicators = lines.filter((l) =>
        /^(ok\s|PASS|FAIL|--- PASS|--- FAIL|Tests:)/.test(l.trimStart())
      ).length;
      if (testIndicators < 2) return;

      pre.setAttribute('data-test-results', 'true');

      const container = document.createElement('div');
      container.className = 'test-results';

      for (const line of lines) {
        const span = document.createElement('span');
        span.className = 'test-line';
        const trimmed = line.trimStart();
        if (/^(PASS|--- PASS|ok\s)/.test(trimmed)) {
          span.classList.add('test-pass');
        } else if (/^(FAIL|--- FAIL)/.test(trimmed)) {
          span.classList.add('test-fail');
        } else if (/^Tests:/.test(trimmed)) {
          span.classList.add('test-summary');
        }
        span.textContent = line;
        container.appendChild(span);
      }
      pre.replaceWith(container);
    });
  }

  /** The card mode the rendered body was built for. */
  private renderedCardMode = false;

  /** Content key of the `knownUsersByEmail` map the rendered body was built for. */
  private renderedKnownUsersKey = '';

  /** Whether `hub.code_span_mentions` was enabled when the rendered body was built. */
  private renderedCodeSpanMentions = false;

  /** Content key of the `knownMentionSlugs` set the rendered body was built for. */
  private renderedKnownMentionSlugsKey = '';

  private effectiveKnownUsersByEmail(): ReadonlyMap<string, string> {
    return this.knownUsersByEmail ?? buildKnownUsersByEmail(this.members, this.currentUserId);
  }

  private effectiveKnownMentionSlugs(): ReadonlySet<string> {
    return this.knownMentionSlugs ?? buildKnownMentionSlugs(this.members, [], this.currentUserId);
  }

  /**
   * Whether this message renders as a choice card (design §4.1): a
   * decision-prompt with decisions, and the browser flag on. The hub omits
   * the fields while the experiment is off; the flag gates presentation.
   */
  private get showsDecisionCard(): boolean {
    const d = this.decisions;
    return this.messageType === 'decision-prompt' && !!d && d.length > 0 && decisionsEnabled();
  }

  /**
   * Whether this message renders as an inline secret-request card (design §4.6):
   * `messageType === 'secret-request'` with `hub.agent_secrets` enabled.
   */
  private get showsSecretRequestCard(): boolean {
    return (
      this.messageType === 'secret-request' &&
      Boolean(this.messageId) &&
      !this.deletedAt &&
      agentSecretsEnabled()
    );
  }

  /**
   * Whether this message renders as a compact secret-response line (design §4.6):
   * `messageType === 'secret-response'` with `hub.agent_secrets` enabled.
   */
  private get showsSecretResponse(): boolean {
    return this.messageType === 'secret-response' && agentSecretsEnabled();
  }

  /**
   * Whether this message renders as an inline command-request card (design §4.11):
   * `messageType === 'command-request'` with `hub.command_requests` enabled.
   */
  private get showsCommandRequestCard(): boolean {
    return (
      this.messageType === 'command-request' &&
      Boolean(this.messageId) &&
      !this.deletedAt &&
      commandRequestsEnabled()
    );
  }

  private syncCommandRequestCard(force = false): void {
    if (!this.showsCommandRequestCard) {
      this.commandRequestAbort?.abort();
      this.commandRequestAbort = null;
      this.commandRequestDetail = null;
      this.commandRequestLoading = false;
      this.commandRequestError = '';
      this.commandRequestErrorStatus = 0;
      this.commandRequestLoadedMsgId = '';
      return;
    }
    if (!force && this.commandRequestLoadedMsgId === this.messageId) {
      return;
    }
    this.commandRequestAbort?.abort();
    const controller = new AbortController();
    this.commandRequestAbort = controller;
    const msgId = this.messageId;
    this.commandRequestLoadedMsgId = msgId;
    this.commandRequestLoading = true;
    this.commandRequestError = '';
    this.commandRequestErrorStatus = 0;
    this.commandRequestDetail = null;

    void fetchCommandRequestDetail(msgId, { signal: controller.signal }).then((res) => {
      if (controller.signal.aborted || this.messageId !== msgId) return;
      this.commandRequestLoading = false;
      if (!res.ok) {
        this.commandRequestError = res.message;
        this.commandRequestErrorStatus = res.status;
        return;
      }
      this.commandRequestDetail = res.detail;
    });
  }

  private syncSecretRequestCard(force = false): void {
    if (!this.showsSecretRequestCard) {
      this.secretRequestAbort?.abort();
      this.secretRequestAbort = null;
      this.secretRequestCard = null;
      this.secretRequestLoading = false;
      this.secretRequestError = '';
      this.secretRequestErrorStatus = 0;
      this.secretRequestLoadedMsgId = '';
      return;
    }
    if (!force && this.secretRequestLoadedMsgId === this.messageId) {
      return;
    }
    this.secretRequestAbort?.abort();
    const controller = new AbortController();
    this.secretRequestAbort = controller;
    const msgId = this.messageId;
    this.secretRequestLoadedMsgId = msgId;
    this.secretRequestLoading = true;
    this.secretRequestError = '';
    this.secretRequestErrorStatus = 0;
    this.secretRequestCard = null;

    void fetchSecretRequestCard(msgId, { signal: controller.signal }).then((res) => {
      if (controller.signal.aborted || this.messageId !== msgId) return;
      this.secretRequestLoading = false;
      if (!res.ok) {
        this.secretRequestError = res.message;
        this.secretRequestErrorStatus = res.status;
        return;
      }
      this.secretRequestCard = res.card;
    });
  }

  /** The text the bubble renders: the intro alone under an action card, or fallback body on secret-request load error. */
  private get displayBody(): string {
    if (this.showsCommandRequestCard) return this.commandRequestDetail?.intro ?? '';
    if (this.showsDecisionCard) return this.decisionIntro ?? '';
    if (this.showsSecretRequestCard) {
      if (this.secretRequestError) return this.body;
      return this.secretRequestCard?.intro ?? '';
    }
    return this.body;
  }

  private async renderContent(): Promise<void> {
    const body = this.displayBody;
    if (!body) {
      this.renderedContent = null;
      return;
    }
    const taskId = ++this.renderTaskId;
    try {
      const renderer = await getMarkdownRenderer();
      if (taskId !== this.renderTaskId) return;
      const renderOpts = {
        sameOriginImagesOnly: true,
        breaks: this.senderIsAgent,
        allowScionArtifactLinks: true,
      };
      const inert =
        typeof renderer.renderInertFragment === 'function'
          ? renderer.renderInertFragment(body, renderOpts)
          : renderer.renderFragment(body, renderOpts);
      rewriteContainerPathElements(inert, this.projectId);
      rewriteArtifactLinkElements(inert);
      const fragment = inert.ownerDocument === document ? inert : document.adoptNode(inert);
      // gs:// links are gated on the message being agent-sent — a user-sent
      // message never links, however the body happens to be spelled.
      const codeSpans = codeSpanMentionsEnabled();
      linkifyRenderedFragment(fragment, {
        artifacts: true,
        gcs: this.senderIsAgent,
        knownUsersByEmail: this.effectiveKnownUsersByEmail(),
        codeSpanMentions: codeSpans,
        knownMentionSlugs: this.effectiveKnownMentionSlugs(),
      });
      this.renderedContent = fragment.hasChildNodes() ? this.contentElement(fragment) : null;
    } catch {
      if (taskId !== this.renderTaskId) return;
      this.renderedContent = null;
    }
  }

  /** Wraps rendered nodes in the clickable `.md-content` element. */
  private contentElement(fragment: DocumentFragment): HTMLElement {
    const content = document.createElement('div');
    content.className = 'md-content';
    content.addEventListener('click', (e) => this.handleContentClick(e));
    content.addEventListener('auxclick', (e) => this.handleContentAuxClick(e));
    content.addEventListener('pointerdown', (e) => this.handleContentPointerDown(e));
    content.addEventListener('contextmenu', (e) => this.handleContentContextMenu(e));
    content.addEventListener('keydown', (e) => this.handleContentKeydown(e));
    content.append(fragment);
    return content;
  }

  private handleContentPointerDown(e: PointerEvent): void {
    const target = (e.target as HTMLElement | null)?.closest<HTMLElement>('.mention[data-mention]');
    if (!target) return;
    const slug = target.getAttribute('data-mention');
    if (!slug) return;
    if (this.hasSelectionForContextMenu(target)) return;
    this.dispatchEvent(
      new CustomEvent<MentionPointerDownDetail>('mention-pointerdown', {
        bubbles: true,
        composed: true,
        detail: { slug, mentionEl: target, originalEvent: e },
      })
    );
  }

  private handleContentContextMenu(e: MouseEvent): void {
    const target = (e.target as HTMLElement | null)?.closest<HTMLElement>('.mention[data-mention]');
    if (!target) return;
    const slug = target.getAttribute('data-mention');
    if (!slug) return;

    const fromKeyboard =
      (e.clientX === 0 && e.clientY === 0) ||
      (typeof PointerEvent !== 'undefined' && e instanceof PointerEvent && e.pointerType === '');
    if (!fromKeyboard && this.hasSelectionForContextMenu(target)) return;

    const ev = new CustomEvent<MentionContextMenuDetail>('mention-contextmenu', {
      bubbles: true,
      composed: true,
      cancelable: true,
      detail: {
        slug,
        mentionEl: target,
        clientX: e.clientX,
        clientY: e.clientY,
        fromKeyboard,
        originalEvent: e,
      },
    });
    if (!this.dispatchEvent(ev)) {
      this.clearContextPressSelection(target);
      e.preventDefault();
      e.stopPropagation();
    }
  }

  private handleContentKeydown(e: KeyboardEvent): void {
    if (e.altKey || e.ctrlKey || e.metaKey) return;
    const target = (e.target as HTMLElement | null)?.closest<HTMLElement>('.mention[data-mention]');
    if (!target) return;
    const slug = target.getAttribute('data-mention');
    if (!slug) return;

    if ((e.key === 'Enter' || e.key === ' ') && !e.shiftKey) {
      e.preventDefault();
      e.stopPropagation();
      this.dispatchEvent(
        new CustomEvent('mention-click', {
          bubbles: true,
          composed: true,
          detail: { slug },
        })
      );
      return;
    }

    if (e.key === 'ContextMenu' || (e.key === 'F10' && e.shiftKey)) {
      const r = target.getBoundingClientRect();
      const ev = new CustomEvent<MentionContextMenuDetail>('mention-contextmenu', {
        bubbles: true,
        composed: true,
        cancelable: true,
        detail: {
          slug,
          mentionEl: target,
          clientX: r.left,
          clientY: r.bottom,
          fromKeyboard: true,
        },
      });
      if (!this.dispatchEvent(ev)) {
        e.preventDefault();
        e.stopPropagation();
      }
    }
  }

  /**
   * Clicking an @mention asks the page to open a DM with that entity. The
   * message itself cannot resolve the slug — only the page knows the member
   * roster — so it just reports the slug and lets the page navigate.
   */
  private handleMentionClick(e: MouseEvent): void {
    const target = (e.target as HTMLElement | null)?.closest('.mention[data-mention]');
    if (!target) return;

    const slug = target.getAttribute('data-mention');
    if (!slug) return;

    e.preventDefault();
    e.stopPropagation();

    this.dispatchEvent(
      new CustomEvent('mention-click', {
        bubbles: true,
        composed: true,
        detail: { slug },
      })
    );
  }

  /**
   * A middle-click fires auxclick, not click: keep it from opening the
   * "#" href of an artifact, gs:// or file path link in a new tab. These
   * links open their preview on a plain click only.
   */
  private handleContentAuxClick(e: MouseEvent): void {
    if (
      (e.target as HTMLElement | null)?.closest(
        '.artifact-link[data-artifact-id], .gcs-link[data-gcs-uri], .path-link[data-file-path]'
      )
    ) {
      e.preventDefault();
    }
  }

  /**
   * Unified click handler for .md-content: delegates to mention or path-link
   * handlers based on the click target.
   */
  private handleContentClick(e: MouseEvent): void {
    // Check for the more specific selectors first.
    const artifactTarget = (e.target as HTMLElement | null)?.closest(
      '.artifact-link[data-artifact-id]'
    ) as HTMLElement | null;
    if (artifactTarget) {
      e.preventDefault();
      e.stopPropagation();
      const id = artifactTarget.dataset.artifactId ?? '';
      const seq = Number(artifactTarget.dataset.artifactSeq ?? '0') || 0;
      if (id) this.openArtifactPreview(id, seq);
      return;
    }
    const gcsTarget = (e.target as HTMLElement | null)?.closest('.gcs-link[data-gcs-uri]');
    if (gcsTarget) {
      this.handleGcsLinkClick(e, gcsTarget as HTMLElement);
      return;
    }
    const pathTarget = (e.target as HTMLElement | null)?.closest(
      '.path-link[data-file-path], .path-image[data-file-path]'
    );
    if (pathTarget) {
      this.handlePathLinkClick(e, pathTarget as HTMLElement);
      return;
    }
    // Fall through to mention click handling.
    this.handleMentionClick(e);
  }

  /**
   * Clicking a file-path link dispatches a composed `path-link-click` event
   * carrying the container path. The chat thread catches it, resolves the
   * project context, and opens a file viewer.
   */
  private handlePathLinkClick(e: MouseEvent, target: HTMLElement): void {
    e.preventDefault();
    e.stopPropagation();

    const filePath = target.dataset.filePath;
    if (!filePath) return;

    this.dispatchEvent(
      new CustomEvent('path-link-click', {
        bubbles: true,
        composed: true,
        detail: { path: filePath },
      })
    );
  }

  /**
   * Clicking a gs:// link parses `data-gcs-uri` and dispatches a composed
   * `gcs-link-click` event carrying the bucket, object and this message's
   * id. Unlike a path-link click, there is no project resolution and no
   * chat-thread round-trip: chat-thread only ever assigns the event detail
   * straight onto the preview target.
   */
  private handleGcsLinkClick(e: MouseEvent, target: HTMLElement): void {
    e.preventDefault();
    e.stopPropagation();

    const uri = target.dataset.gcsUri;
    if (!uri) return;
    const parsed = parseGcsUri(uri);
    if (!parsed) return;
    const name = parsed.object.split('/').pop() || parsed.object;

    this.dispatchEvent(
      new CustomEvent('gcs-link-click', {
        bubbles: true,
        composed: true,
        detail: { bucket: parsed.bucket, object: parsed.object, name, messageId: this.messageId },
      })
    );
  }

  /** Render the reply preview block above the bubble content. */
  private renderReplyPreview() {
    if (!this.replyPreview) return nothing;
    const { messageId, senderName, content, unavailable, senderDeleted } = this.replyPreview;
    if (unavailable) {
      // The quoted message is gone: a muted quote with nothing to jump to.
      return html`
        <div class="reply-preview unavailable">
          <span class="reply-content">${content || '[no longer available]'}</span>
        </div>
      `;
    }
    return html`
      <div class="reply-preview" @click=${() => this.handleScrollToMessage(messageId)}>
        <span
          class="reply-sender${senderDeleted ? ' deleted' : ''}"
          title=${senderDeleted ? DELETED_SENDER_TOOLTIP : nothing}
          >${senderName}</span
        >
        <span class="reply-content">${content}</span>
      </div>
    `;
  }

  private handleScrollToMessage(messageId: string) {
    this.dispatchEvent(
      new CustomEvent('scroll-to-message', {
        bubbles: true,
        composed: true,
        detail: { messageId },
      })
    );
  }

  override render() {
    if (this.showsDecisionResponse && !this.deletedAt) return this.renderDecisionResponse();
    if (this.showsSecretResponse && !this.deletedAt) return this.renderSecretResponse();
    const dirClass = this.fromAgent ? 'from-agent' : 'from-user';
    const groupClass = !this.showHeader ? ' grouped' : '';
    const isDeleted = !!this.deletedAt;
    // An attachment-only message (ptone/scion#6146) has no text: its
    // attachments render without an empty text bubble above them.
    const decisionCard = this.showsDecisionCard;
    const secretRequestCard = this.showsSecretRequestCard && !isDeleted;
    const commandRequestCard = this.showsCommandRequestCard && !isDeleted;
    const hasActionCard = decisionCard || secretRequestCard || commandRequestCard;
    const attachmentOnly =
      !hasActionCard &&
      !(this.body ?? '').trim() &&
      ((this.attachmentRefs?.length ?? 0) > 0 || (this.attachments?.length ?? 0) > 0);
    // The More actions dots sit inside the text bubble.
    // All bubbles move reactions into the desktop context menu (and mobile
    // action sheet), omitting the inline react button to reclaim space.
    const wrapActions = !hasActionCard || !!this.displayBody.trim();
    const contentActions = `${this.actionsEnabled ? ' has-actions' : ''}${
      this.actionsEnabled && !wrapActions ? ' no-wrap-actions' : ''
    }`;

    return html`
      <div
        class="message-wrapper ${dirClass}${groupClass}${this.actionsFocused
          ? ' actions-focused'
          : ''}"
      >
        ${this.showHeader && this.fromAgent
          ? (() => {
              const resolvedAvatar = this.senderIsAgent
                ? resolveRenderableAvatar(this.senderAvatar)
                : null;
              return html`
                <div class="agent-header-row">
                  ${resolvedAvatar
                    ? html`<div class="avatar-portrait${this.senderDeleted ? ' deleted' : ''}">
                        <scion-agent-avatar
                          family=${resolvedAvatar.family}
                          version=${resolvedAvatar.version ?? ''}
                          body=${resolvedAvatar.body}
                          finish=${resolvedAvatar.finish}
                          .manifest=${resolvedAvatar.manifest ?? null}
                          placement="message"
                          size="35"
                          state="static"
                          phase-seed=${this.senderId || this.sender}
                        ></scion-agent-avatar>
                      </div>`
                    : !this.senderIsAgent
                      ? html`<scion-chat-avatar
                          class="avatar${this.senderDeleted ? ' deleted' : ''}"
                          name=${this.senderName || this.agentSlug || this.sender || ''}
                          color-seed=${this.senderId || ''}
                          avatar-url=${this.senderDeleted ? '' : this.senderAvatarUrl || ''}
                          size="32"
                        ></scion-chat-avatar>`
                      : html`<div
                          class="avatar${this.senderDeleted ? ' deleted' : ''}"
                          style="background: ${this.getAvatarColor()}"
                        >
                          ${this.getInitials()}
                        </div>`}
                  <div class="bubble-header">
                    <span
                      class="sender-name${this.senderDeleted ? ' deleted' : ''}"
                      title=${this.senderDeleted ? DELETED_SENDER_TOOLTIP : nothing}
                      >${this.senderName || this.sender}</span
                    >
                    ${this.senderProjectSlug
                      ? html`<span class="cross-project-label">${this.senderProjectSlug}</span>`
                      : nothing}
                    ${this.routedTo
                      ? html`<span class="routed-to"> &rarr; ${this.routedTo}</span>`
                      : nothing}
                    <span class="msg-time" title=${this.formatTimeTitle()}
                      >${this.formatTime()}</span
                    >
                    ${this.editedAt ? html`<span class="edited-label">(edited)</span>` : nothing}
                    ${this.renderStarIndicator()}
                  </div>
                </div>
              `;
            })()
          : nothing}
        <div
          class="bubble${attachmentOnly && !isDeleted && this.actionsEnabled
            ? ' actions-corner'
            : ''}${hasActionCard && !isDeleted ? ' decision' : ''}"
        >
          ${this.showHeader && !this.fromAgent && this.routedTo
            ? html`
                <div class="bubble-header">
                  <span class="sender-name">${this.senderName || this.sender}</span>
                  ${this.senderProjectSlug
                    ? html`<span class="cross-project-label">${this.senderProjectSlug}</span>`
                    : nothing}
                  <span class="routed-to"> &rarr; ${this.routedTo}</span>
                  <span class="msg-time" title=${this.formatTimeTitle()}>${this.formatTime()}</span>
                  ${this.editedAt ? html`<span class="edited-label">(edited)</span>` : nothing}
                  ${this.renderStarIndicator()}
                </div>
              `
            : nothing}
          ${this.renderAuthorizedBy()} ${this.replyPreview ? this.renderReplyPreview() : nothing}
          ${isDeleted
            ? html`<div class="bubble-content${contentActions}">
                ${wrapActions ? this.renderActionsButton() : nothing}<span class="deleted-message"
                  >This message was deleted</span
                >${wrapActions ? nothing : this.renderActionsButton()}
              </div>`
            : attachmentOnly
              ? nothing
              : html`<div class="bubble-content${contentActions}">
                  ${wrapActions ? this.renderActionsButton() : nothing}${hasActionCard &&
                  !this.displayBody.trim()
                    ? nothing
                    : this.renderBody()}${decisionCard
                    ? this.renderDecisionCard()
                    : secretRequestCard
                      ? this.renderSecretRequestCard()
                      : commandRequestCard
                        ? this.renderCommandRequestCard()
                        : nothing}${wrapActions ? nothing : this.renderActionsButton()}
                </div>`}
          ${isDeleted ? nothing : this.renderAttachments()}
          ${isDeleted || decisionCard ? nothing : this.renderArtifactChips()}
          ${isDeleted ? nothing : this.renderBadges()} ${this.renderReactions()}
          ${isDeleted ? nothing : this.renderDeliveryStateRow()}
          ${this.showsStarMeta() ? this.renderStarMeta() : nothing}
          ${attachmentOnly && !isDeleted ? this.renderActionsButton() : nothing}
          ${this.renderActionsHelp()}
        </div>
      </div>
      ${this.renderReactionPicker()} ${this.renderFullPreview()}
      ${this.renderMarkdownExecuteDialog()}
    `;
  }

  /** The keys that move the message-list tab stop between messages. */
  private static readonly NAV_KEYS = new Set(['ArrowUp', 'ArrowDown', 'Home', 'End']);

  @state() private actionsFocused = false;

  /**
   * The More actions button: a native button (Enter and Space open the
   * menu) carrying the message context in its name. Up/Down/Home/End ask
   * the thread to move the tab stop (`message-actions-nav`); activation,
   * Shift+F10 and the ContextMenu key ask it to open the menu here
   * (`message-actions-open`). Nothing else is intercepted.
   */
  private renderActionsButton(): TemplateResult | typeof nothing {
    if (!this.actionsEnabled) return nothing;
    const who = this.senderName || this.sender;
    const whoLabel = this.senderDeleted ? `${who} (deleted)` : who;
    const label = `More actions, message from ${whoLabel}, ${this.formatTime()}`;
    const active = this.actionsTabIndex === 0;
    return html`<button
      type="button"
      class="msg-actions"
      tabindex=${this.actionsTabIndex}
      aria-label=${label}
      aria-haspopup="menu"
      aria-expanded=${this.actionsExpanded ? 'true' : 'false'}
      aria-describedby=${active ? 'actions-help' : nothing}
      @click=${this.handleActionsClick}
      @keydown=${this.handleActionsKeydown}
      @focus=${(): void => {
        this.actionsFocused = true;
      }}
      @blur=${(): void => {
        this.actionsFocused = false;
      }}
    >
      <sl-icon name="three-dots-vertical" aria-hidden="true"></sl-icon>
    </button>`;
  }

  /**
   * The tab stop's usage hint (the button's aria-describedby). It renders
   * outside the text bubble so the bubble's text stays the message alone.
   */
  private renderActionsHelp(): TemplateResult | typeof nothing {
    if (!this.actionsEnabled || this.actionsTabIndex !== 0) return nothing;
    return html`<span class="actions-help" id="actions-help"
      >Up and Down arrows move between messages. Shift+F10 also opens the menu. Tab leaves the
      messages.</span
    >`;
  }

  private handleActionsClick = (e: MouseEvent): void => {
    e.stopPropagation();
    this.dispatchActions('message-actions-open', {});
  };

  private handleActionsKeydown = (e: KeyboardEvent): void => {
    if (e.altKey || e.ctrlKey || e.metaKey) return;
    if (ScionChatMessage.NAV_KEYS.has(e.key) && !e.shiftKey) {
      e.preventDefault();
      e.stopPropagation();
      this.dispatchActions('message-actions-nav', { key: e.key });
      return;
    }
    if (e.key === 'ContextMenu' || (e.key === 'F10' && e.shiftKey)) {
      e.preventDefault();
      e.stopPropagation();
      this.dispatchActions('message-actions-open', {});
    }
  };

  private dispatchActions(type: string, extra: Record<string, unknown>): void {
    this.dispatchEvent(
      new CustomEvent(type, {
        detail: { messageId: this.messageId, ...extra },
        bubbles: true,
        composed: true,
      })
    );
  }

  /** Whether reactions UI is active for this message (flag on and not deleted). */
  private get reactionsFeatureEnabled(): boolean {
    return chatReactionsEnabled() && !this.deletedAt;
  }

  /** Chip row under the message body; hidden when deleted, flag off, or empty. */
  private renderReactions(): TemplateResult | typeof nothing {
    if (!this.reactionsFeatureEnabled) return nothing;
    const items = this.reactions?.items;
    if (!items || items.length === 0) return nothing;
    return html`<div class="reactions" role="group" aria-label="Reactions">
      ${items.map((item) => this.renderReactionChip(item))}
      ${this.canReact
        ? html`<button
            type="button"
            class="reaction-chip reaction-add-chip"
            aria-label="Add reaction"
            aria-haspopup="grid"
            aria-expanded=${this.reactionPickerOpen ? 'true' : 'false'}
            title="Add reaction"
            @click=${(e: MouseEvent) => this.handleOpenReactionPicker(e)}
          >
            <sl-icon name="emoji-smile" aria-hidden="true"></sl-icon>
          </button>`
        : nothing}
    </div>`;
  }

  private renderReactionChip(item: ReactionSummary): TemplateResult {
    const mine = !!item.mine;
    return html`<button
      type="button"
      class="reaction-chip${mine ? ' mine' : ''}"
      data-emoji=${item.emoji}
      aria-pressed=${mine ? 'true' : 'false'}
      aria-label=${formatReactionAriaLabel(item)}
      title=${formatReactionTooltip(item)}
      ?disabled=${!this.canReact}
      @click=${(e: MouseEvent) => this.handleReactionChipClick(e, item.emoji)}
    >
      <span class="reaction-emoji" aria-hidden="true">${item.emoji}</span>
      <span class="reaction-count" aria-hidden="true">${item.count}</span>
    </button>`;
  }

  /** Lazily rendered `sl-popup` grid of the 12 curated emojis. */
  private renderReactionPicker(): TemplateResult | typeof nothing {
    if (!this.reactionPickerOpen || !this.reactionsFeatureEnabled || !this.canReact) {
      return nothing;
    }
    const cols = 4;
    const mineSet = new Set(
      (this.reactions?.items ?? []).filter((it) => it.mine).map((it) => it.emoji)
    );
    const rows: Array<typeof REACTION_EMOJIS> = [];
    for (let i = 0; i < REACTION_EMOJIS.length; i += cols) {
      rows.push(REACTION_EMOJIS.slice(i, i + cols));
    }
    // Right-aligned (.from-user) messages sit adjacent to the right-hand
    // Members sidebar, so align the popup to the trigger's right edge
    // (`top-end`) and keep shift/flip bounded to the enclosing thread host
    // (when mounted inside `<scion-chat-thread>`'s shadow root) so the picker
    // never extends underneath `.v2-members`.
    const placement = this.fromAgent ? 'top-start' : 'top-end';
    const root = this.getRootNode();
    const boundary = root instanceof ShadowRoot ? root.host : undefined;
    return html`<sl-popup
      active
      placement=${placement}
      distance="6"
      flip
      .flipBoundary=${boundary}
      shift
      shift-padding="8"
      .shiftBoundary=${boundary}
      strategy="fixed"
      .anchor=${this._reactionPickerAnchorEl}
    >
      <div
        class="reaction-picker"
        role="grid"
        aria-label="Choose a reaction"
        @keydown=${this.handleReactionPickerKeydown}
        @focusout=${this.handleReactionPickerFocusOut}
      >
        ${rows.map(
          (row, rowIdx) =>
            html`<div class="reaction-picker-row" role="row">
              ${row.map((entry, colIdx) => {
                const idx = rowIdx * cols + colIdx;
                const mine = mineSet.has(entry.glyph);
                return html`<div class="reaction-picker-cell" role="gridcell">
                  <button
                    type="button"
                    class="reaction-picker-btn${mine ? ' mine' : ''}"
                    data-emoji=${entry.glyph}
                    data-picker-index=${idx}
                    tabindex=${idx === this.reactionPickerActiveIdx ? '0' : '-1'}
                    aria-label="${entry.glyph} ${entry.name}"
                    aria-pressed=${mine ? 'true' : 'false'}
                    title=":${entry.name}:"
                    @click=${(e: MouseEvent) => this.handlePickerEmojiClick(e, entry.glyph)}
                  >
                    ${entry.glyph}
                  </button>
                </div>`;
              })}
            </div>`
        )}
      </div>
    </sl-popup>`;
  }

  private handleReactionChipClick(e: MouseEvent, emoji: string): void {
    e.stopPropagation();
    if (!this.reactionsFeatureEnabled || !this.canReact) return;
    const isKeyboardOrFocused =
      e.detail === 0 || (this.renderRoot as ShadowRoot | null)?.activeElement === e.currentTarget;
    if (isKeyboardOrFocused && (this.reactions?.items?.length ?? 0) === 1) {
      const only = this.reactions?.items[0];
      if (only && only.emoji === emoji && only.mine && only.count <= 1) {
        this._pendingReactionFocusFallback = true;
      }
    }
    this.dispatchReactionToggle(emoji);
  }

  private handleOpenReactionPicker(e: MouseEvent): void {
    e.stopPropagation();
    if (!this.reactionsFeatureEnabled || !this.canReact) return;
    const trigger = e.currentTarget as HTMLElement | null;
    if (this.reactionPickerOpen && this._reactionPickerAnchorEl === trigger) {
      this.closeReactionPicker(false);
      return;
    }
    this._reactionPickerAnchorEl = trigger;
    this.reactionPickerActiveIdx = 0;
    this.reactionPickerOpen = true;
    this.attachReactionOutsideListener();
    void this.updateComplete.then(() => {
      const firstBtn = this.renderRoot?.querySelector<HTMLButtonElement>('.reaction-picker-btn');
      firstBtn?.focus();
    });
  }

  private selectPickerEmoji(emoji: string, restoreFocus: boolean): void {
    this.closeReactionPicker(restoreFocus);
    if (!this.reactionsFeatureEnabled || !this.canReact) return;
    if (restoreFocus) {
      this._pendingReactionFocusFallback = true;
    }
    this.dispatchReactionToggle(emoji);
  }

  private handlePickerEmojiClick(e: MouseEvent, emoji: string): void {
    e.stopPropagation();
    // Restore focus to the trigger on keyboard-initiated click (detail === 0).
    this.selectPickerEmoji(emoji, e.detail === 0);
  }

  private handleReactionPickerFocusOut = (e: FocusEvent): void => {
    const picker = this.renderRoot?.querySelector('.reaction-picker');
    const related = e.relatedTarget as Node | null;
    if (related && picker && picker.contains(related)) return;
    if (related && this._reactionPickerAnchorEl && related === this._reactionPickerAnchorEl) return;
    this.closeReactionPicker(false);
  };

  private handleReactionPickerKeydown = (e: KeyboardEvent): void => {
    if (e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      this.closeReactionPicker(true);
      return;
    }
    if (e.key === 'Enter' || e.key === ' ') {
      const target = (e.target as HTMLElement | null)?.closest<HTMLButtonElement>(
        '.reaction-picker-btn'
      );
      const emoji = target?.dataset.emoji;
      if (emoji) {
        e.preventDefault();
        e.stopPropagation();
        this.selectPickerEmoji(emoji, true);
      }
      return;
    }
    const cols = 4;
    const buttons = Array.from(
      this.renderRoot?.querySelectorAll<HTMLButtonElement>('.reaction-picker-btn') ?? []
    );
    if (buttons.length === 0) return;
    const activeEl = (this.renderRoot as ShadowRoot | null)?.activeElement as HTMLElement | null;
    const currentIdx = Math.max(0, buttons.indexOf(activeEl as HTMLButtonElement));
    let nextIdx: number;
    if (e.key === 'ArrowRight') nextIdx = (currentIdx + 1) % buttons.length;
    else if (e.key === 'ArrowLeft') nextIdx = (currentIdx - 1 + buttons.length) % buttons.length;
    else if (e.key === 'ArrowDown') nextIdx = (currentIdx + cols) % buttons.length;
    else if (e.key === 'ArrowUp') nextIdx = (currentIdx - cols + buttons.length) % buttons.length;
    else if (e.key === 'Home') nextIdx = 0;
    else if (e.key === 'End') nextIdx = buttons.length - 1;
    else return;

    e.preventDefault();
    e.stopPropagation();
    this.reactionPickerActiveIdx = nextIdx;
    buttons[nextIdx]?.focus();
  };

  private dispatchReactionToggle(emoji: string): void {
    this.dispatchEvent(
      new CustomEvent('reaction-toggle', {
        detail: { messageId: this.messageId, emoji },
        bubbles: true,
        composed: true,
      })
    );
  }

  private attachReactionOutsideListener(): void {
    this.detachReactionOutsideListener();
    this._boundReactionOutsideClick = (e: PointerEvent): void => {
      const path = e.composedPath();
      const picker = this.renderRoot?.querySelector('.reaction-picker');
      if (picker && path.includes(picker)) return;
      if (this._reactionPickerAnchorEl && path.includes(this._reactionPickerAnchorEl)) return;
      this.closeReactionPicker(false);
    };
    document.addEventListener('pointerdown', this._boundReactionOutsideClick, true);
  }

  private detachReactionOutsideListener(): void {
    if (this._boundReactionOutsideClick) {
      document.removeEventListener('pointerdown', this._boundReactionOutsideClick, true);
      this._boundReactionOutsideClick = null;
    }
  }

  private closeReactionPicker(restoreFocus: boolean): void {
    this.detachReactionOutsideListener();
    const anchor = this._reactionPickerAnchorEl;
    if (this.reactionPickerOpen) {
      this.reactionPickerOpen = false;
    }
    this._reactionPickerAnchorEl = null;
    if (restoreFocus && anchor && anchor.isConnected) {
      anchor.focus();
    }
  }

  /** Whether the star shows in the gutter (a starred row without a header). */
  private showsStarMeta(): boolean {
    return this.starred && !this.deletedAt && !this.hasHeaderMeta();
  }

  /** Whether this rendering shows a header carrying the time (and the star). */
  private hasHeaderMeta(): boolean {
    return this.showHeader && (this.fromAgent || !!this.routedTo);
  }

  /**
   * The private starred indicator: a filled star with the accessible name
   * "Starred by you". It is an image, not a control, so it adds no tab stop.
   */
  private renderStarIndicator(): TemplateResult | typeof nothing {
    if (!this.starred || this.deletedAt) return nothing;
    return html`<span
      class="star-indicator"
      role="img"
      aria-label="Starred by you"
      title="Starred by you"
      ><sl-icon name="star-fill" aria-hidden="true"></sl-icon
    ></span>`;
  }

  /** The indicator on its own meta line, for renderings without a header. */
  private renderStarMeta(): TemplateResult | typeof nothing {
    if (!this.starred) return nothing;
    return html`<div class="star-meta">${this.renderStarIndicator()}</div>`;
  }

  /** Render delivery state and any downgraded-interrupt note together. */
  private renderDeliveryStateRow() {
    const state = this.renderDeliveryState();
    const downgraded = this.renderInterruptDowngraded();
    if (state === nothing && downgraded === nothing) return nothing;
    if (downgraded === nothing) return state;
    return html`<div class="delivery-state-row">${state}${downgraded}</div>`;
  }

  /**
   * Render a subtle indicator when "Send with interruption" was downgraded to
   * a normal queued/buffered delivery because the agent was not running yet
   * (ptone/scion#2832).
   */
  private renderInterruptDowngraded() {
    if (!this.interruptDowngraded || this.fromAgent) return nothing;
    if (
      this.dispatchState === 'failed' ||
      this.dispatchState === 'deferred' ||
      this.dispatchState === 'no_recipient' ||
      this.dispatchState === 'not_applicable'
    ) {
      return nothing;
    }
    return html`
      <sl-tooltip
        content="Agent was not running yet; sent as a normal queued message instead of interrupting"
        hoist
      >
        <div class="delivery-state interrupt-downgraded">
          <sl-icon name="clock" aria-hidden="true"></sl-icon>
          Queued (not interrupted)
        </div>
      </sl-tooltip>
    `;
  }

  /** Render delivery state indicator for outbound (user-sent) messages. */
  private renderDeliveryState() {
    if (!this.dispatchState) return nothing;
    // Failed delivery states are shown to every human participant in the
    // conversation, not only the sender (where `fromAgent` means "not my
    // message" in v2). Agent-sent messages never render delivery states.
    if (this.dispatchState === 'failed') {
      if (this.senderIsAgent || this.sender?.startsWith('agent:')) return nothing;
    } else if (this.fromAgent) {
      return nothing;
    }

    switch (this.dispatchState) {
      case 'pending':
        return html`
          <div class="delivery-state pending">
            <sl-icon name="clock"></sl-icon>
            Sending…
          </div>
        `;
      case 'resuming':
        // ptone/scion#9015: client-only state while the hub auto-resumes an
        // idle- or stalled-suspended agent before dispatching the message.
        return html`
          <div class="delivery-state pending resuming">
            <sl-icon name="hourglass-split"></sl-icon>
            Resuming agent…
          </div>
        `;
      case 'waking':
        // Client-only state (chat-wake.ts): the user chose "Wake and send"
        // and the hub is resuming the suspended agent before delivery.
        return html`
          <div class="delivery-state pending waking">
            <sl-icon name="hourglass-split"></sl-icon>
            Waking agent…
          </div>
        `;
      case 'dispatched':
        // ptone/scion#4480: "dispatched" means the hub handed the message
        // to the agent's runtime, which buffered it. It is not confirmation
        // the agent read it, so it says "Accepted"; "Seen" needs the read
        // watermark.
        return this.seen
          ? html`
              <div class="delivery-state seen">
                <sl-icon name="check2-all"></sl-icon>
                Seen
              </div>
            `
          : html`
              <div class="delivery-state dispatched">
                <sl-icon name="check2"></sl-icon>
                Accepted
              </div>
            `;
      case 'delivered':
        // ptone/scion#9015: the broker confirmed session injection succeeded
        // (or conduit deliver-message finished). "Seen" still takes precedence
        // once the read watermark passes this message.
        return this.seen
          ? html`
              <div class="delivery-state seen">
                <sl-icon name="check2-all"></sl-icon>
                Seen
              </div>
            `
          : html`
              <div class="delivery-state delivered">
                <sl-icon name="check2"></sl-icon>
                Delivered
              </div>
            `;
      case 'not_applicable':
        // ptone/scion#10525: recorded without live delivery (e.g. comment-free
        // decision confirmation); render no delivery badge.
        return nothing;
      case 'deferred':
        // F5 (p2a-r2 review): design agent-reincarnate §3.7 — the
        // recipient is mid-`scion reincarnate`. The message was saved to
        // history for catch-up, not dropped and not yet dispatched.
        // Distinct from "failed" (no icon/wording overlap) and from
        // "pending" (that's a normal in-flight send, this is a deliberate
        // hold).
        return html`
          <sl-tooltip
            content="Agent is reincarnating; message saved and will be seen on catch-up"
            hoist
          >
            <div class="delivery-state deferred">
              <sl-icon name="pause-circle"></sl-icon>
              Deferred: agent is reincarnating (saved)
            </div>
          </sl-tooltip>
        `;
      case 'no_recipient':
        // A thread message that resolved no agent recipient: it was saved
        // to the thread, but no agent was given it. When suppressed within
        // the per-user/per-conversation deduplication window (ptone/scion#10880),
        // render only a subtle icon with a hover tooltip so human-to-human
        // threads stay quiet while preserving the status on hover.
        if (this.suppressNoRecipientNotice) {
          return html`
            <sl-tooltip content="Not delivered to any agent — mention an agent to send it" hoist>
              <div
                class="delivery-state no-recipient no-recipient-subtle"
                role="status"
                aria-label="Not delivered to any agent — mention an agent to send it"
              >
                <sl-icon name="info-circle" aria-hidden="true"></sl-icon>
              </div>
            </sl-tooltip>
          `;
        }
        return html`
          <sl-tooltip content="Mention an agent to send it to that agent" hoist>
            <div class="delivery-state no-recipient">
              <sl-icon name="info-circle"></sl-icon>
              Not delivered to any agent, mention an agent to send it
            </div>
          </sl-tooltip>
        `;
      case 'partial':
        // ptone/scion#10322: the runtime pasted the message, but no
        // confirmation hook fired; render a warning-toned "Unconfirmed" badge
        // so live SSE partial updates stay visible rather than disappearing.
        return html`
          <sl-tooltip content="Delivery unconfirmed: check before resending" hoist>
            <div class="delivery-state partial">
              <sl-icon name="exclamation-triangle"></sl-icon>
              Unconfirmed
            </div>
          </sl-tooltip>
        `;
      case 'failed': {
        // nc-delivery-unreachable: distinguish "the agent can't receive this
        // at all" from a generic dispatch failure. Prefer the machine-readable
        // code; history rows sent before that field existed fall back to
        // matching the reason prefix.
        const isUnreachable =
          this.dispatchFailureCode === 'agent_unreachable' ||
          (!this.dispatchFailureCode && this.dispatchFailureReason.startsWith('Agent unreachable'));
        // ptone/scion#7405 / ptone/scion#8678: pending-TTL expiry and
        // unknown-outcome finalization both mean dispatch confirmation was
        // lost or never completed — delivery may already have occurred, so show
        // "Delivery unconfirmed" rather than claiming a definite failure.
        const isUnconfirmed =
          this.dispatchFailureCode === 'delivery_unconfirmed' ||
          (!this.dispatchFailureCode &&
            (this.dispatchFailureReason === 'expired: stuck in pending state beyond TTL' ||
              this.dispatchFailureReason === 'dispatch outcome unknown'));
        if (isUnconfirmed) {
          return html`
            <sl-tooltip
              content="Delivery unconfirmed: it may have been delivered; check before resending"
              hoist
            >
              <div class="delivery-state failed">
                <sl-icon name="exclamation-triangle"></sl-icon>
                Delivery unconfirmed
              </div>
            </sl-tooltip>
          `;
        }
        if (isDeletedUnreachableReason(this.dispatchFailureReason, this.dispatchFailureCode)) {
          return html`
            <sl-tooltip content=${DELETED_AGENT_TOOLTIP} hoist>
              <div class="delivery-state failed">
                <sl-icon name="exclamation-triangle"></sl-icon>
                ${formatDeletedAgentLabel(this.routedTo)}
              </div>
            </sl-tooltip>
          `;
        }
        return html`
          <sl-tooltip content=${this.dispatchFailureReason || 'Delivery failed'} hoist>
            <div class="delivery-state failed">
              <sl-icon name="exclamation-triangle"></sl-icon>
              ${isUnreachable ? 'Agent unreachable' : 'Failed'}
            </div>
          </sl-tooltip>
        `;
      }
      default:
        return nothing;
    }
  }

  private renderDecisionCard(): TemplateResult {
    return html`<scion-chat-decisions
      .messageId=${this.messageId}
      .decisions=${this.decisions ?? []}
      .answerMode=${this.answerMode}
      .currentUserId=${this.currentUserId}
      .answerability=${this.answerability ?? ANSWERABLE}
      .createdAt=${this.timestamp}
      .conversationLabel=${this.conversationLabel}
      .artifactRefs=${this.artifactRefs}
      .intro=${this.displayBody}
      @decision-artifact-open=${(e: CustomEvent<DecisionArtifactOpenDetail>): void => {
        this.openArtifactPreview(e.detail.id, e.detail.seq, e.detail.title);
      }}
    ></scion-chat-decisions>`;
  }

  private renderSecretRequestCard(): TemplateResult {
    if (this.secretRequestLoading) {
      return html`<div class="secret-request-status" role="status">
        <sl-spinner></sl-spinner>
        <span>Loading secret request…</span>
      </div>`;
    }
    if (this.secretRequestError || !this.secretRequestCard) {
      return html`<div class="secret-request-status error" role="alert">
        <sl-icon name="exclamation-circle" aria-hidden="true"></sl-icon>
        <span>${this.secretRequestError || 'Unable to load secret request.'}</span>
        ${this.secretRequestErrorStatus !== 403 && this.secretRequestErrorStatus !== 404
          ? html`<sl-button size="small" @click=${(): void => this.syncSecretRequestCard(true)}>
              Retry
            </sl-button>`
          : nothing}
      </div>`;
    }
    const card = this.secretRequestCard;
    return html`<scion-chat-secret-request
      .messageId=${card.messageId}
      .rows=${card.rows}
      .agentName=${card.agentName}
      .projectName=${card.projectName ?? ''}
      .threadId=${card.threadId ?? ''}
      .currentUserId=${this.currentUserId}
      .canRespond=${card.canRespond}
      .reason=${card.reason ?? ''}
      surface="native"
      @secret-request-refreshed=${(e: CustomEvent<{ card: SecretRequestCardResponse }>): void => {
        if (e.detail?.card) {
          this.secretRequestCard = e.detail.card;
        }
      }}
    ></scion-chat-secret-request>`;
  }

  private renderCommandRequestCard(): TemplateResult {
    if (this.commandRequestLoading) {
      return html`<div class="command-request-status" role="status">
        <sl-spinner></sl-spinner>
        <span>Loading command request…</span>
      </div>`;
    }
    if (this.commandRequestError || !this.commandRequestDetail) {
      return html`<div class="command-request-status error" role="alert">
        <sl-icon name="exclamation-circle" aria-hidden="true"></sl-icon>
        <span>${this.commandRequestError || 'Unable to load command request.'}</span>
        ${this.commandRequestErrorStatus !== 403 && this.commandRequestErrorStatus !== 404
          ? html`<sl-button size="small" @click=${(): void => this.syncCommandRequestCard(true)}>
              Retry
            </sl-button>`
          : nothing}
      </div>`;
    }
    const detail = this.commandRequestDetail;
    return html`<scion-chat-command-request
      .detail=${detail}
      .currentUserId=${this.currentUserId}
      surface="native"
    ></scion-chat-command-request>`;
  }

  private renderSecretResponse(): TemplateResult {
    const own = Boolean(
      this.currentUserId && this.senderId && this.senderId === this.currentUserId
    );
    const lane = own ? 'own' : 'other';
    return html`<div class="secret-response-row ${lane}" data-testid="secret-response-row">
      <div class="secret-response-line">
        <sl-icon name="shield-lock" aria-hidden="true"></sl-icon>
        <div class="secret-response-body">${this.renderBody()}</div>
        ${this.timestamp
          ? html`<span class="msg-time" title=${this.formatTimeTitle()}>${this.formatTime()}</span>`
          : nothing}
      </div>
    </div>`;
  }

  /**
   * Whether this message renders as a compact decision-response line
   * (design §4.6): a decision-response carrying its view, and the browser
   * flag on (double gate, as for the card).
   */
  private get showsDecisionResponse(): boolean {
    return (
      this.messageType === 'decision-response' &&
      !!(this.decisionResponse || this.decisionResponseSet) &&
      decisionsEnabled()
    );
  }

  /**
   * The response line in the answerer's lane (or the left lane for an
   * agent-sent interpreted response), attributed by `answeredByUserId`
   * rather than message sender (ptone/scion#7775).
   */
  private renderDecisionResponse(): TemplateResult {
    const first = this.decisionResponse ?? this.decisionResponseSet?.answers?.[0];
    const answeredByUserId = first?.answeredByUserId ?? '';
    const answeredByName = first?.answeredByName ?? '';
    const provenance = first?.provenance ?? '';
    const own = Boolean(this.currentUserId && answeredByUserId === this.currentUserId);
    const interpreted = provenance === 'agent_interpreted';
    const lane = !interpreted && own ? 'own' : 'other';
    const fallbackAnswerer = !interpreted && !this.senderIsAgent ? this.senderName : '';
    const answererName = own ? 'you' : answeredByName || fallbackAnswerer || 'Someone';
    const agentName = interpreted ? (this.senderName || this.sender).replace(/^agent:/, '') : '';
    return html`<div class="decision-response-row ${lane}">
      <scion-chat-decision-response
        lane=${lane}
        .response=${this.decisionResponse}
        .responseSet=${this.decisionResponseSet}
        .isOwnAnswerer=${own}
        answererName=${answererName}
        agentName=${agentName}
        timestamp=${this.timestamp}
        dispatchState=${this.dispatchState}
      ></scion-chat-decision-response>
    </div>`;
  }

  private renderBody() {
    if (!this.renderedContent) {
      return html`<div class="plain-text">${this.displayBody}</div>`;
    }
    return this.renderedContent;
  }

  private renderBadges() {
    const hasBadges = this.urgent || this.broadcasted || (this.channel && this.channel !== 'web');
    if (!hasBadges) return nothing;

    return html`
      <div class="badges">
        ${this.urgent ? html`<span class="badge badge-urgent">urgent</span>` : nothing}
        ${this.broadcasted ? html`<span class="badge badge-broadcast">broadcast</span>` : nothing}
        ${this.channel && this.channel !== 'web'
          ? html`<span class="badge badge-channel">via ${this.channel}</span>`
          : nothing}
      </div>
    `;
  }

  private renderAttachments() {
    // W7: Render structured attachment refs (v2 mode).
    if (this.attachmentRefs && this.attachmentRefs.length > 0) {
      return this.renderV2Attachments();
    }

    // Wave-1: Render file path chips.
    if (!this.attachments || this.attachments.length === 0) return nothing;

    return html`
      <div class="attachments">
        ${this.attachments.map(
          (path) => html`
            <sl-tooltip content=${path} hoist>
              <span class="attachment-chip">
                <sl-icon name="paperclip"></sl-icon>
                ${this.basename(path)}
              </span>
            </sl-tooltip>
          `
        )}
      </div>
    `;
  }

  /**
   * Render W7 structured attachments: inline images, code previews for text
   * files, and download chips for everything else.
   */
  private renderV2Attachments() {
    const images = this.attachmentRefs.filter((a) => IMAGE_MIMES.has(a.mime));
    const rest = this.attachmentRefs.filter((a) => !IMAGE_MIMES.has(a.mime));
    const previewable = rest.filter(isTextPreviewable);
    const files = rest.filter((a) => !isTextPreviewable(a));

    return html`
      ${images.length > 0
        ? html`
            <div class="attachment-images">
              ${images.map(
                (img) => html`
                  <div class="image-preview-wrapper">
                    <button
                      type="button"
                      class="image-expand"
                      title="${img.name} — click to expand"
                      aria-label="Expand ${img.name}"
                      @click=${() => this.openFullPreview(img)}
                    >
                      <img
                        class="attachment-image"
                        src=${attachmentURL(img.id)}
                        alt=${img.name}
                        loading="lazy"
                        style=${styleMap(imageThumbStyle(knownImageSize(img)))}
                      />
                    </button>
                    <div class="image-actions">
                      <sl-icon-button
                        name="arrows-angle-expand"
                        label="Expand ${img.name}"
                        @click=${() => this.openFullPreview(img)}
                      ></sl-icon-button>
                      <sl-icon-button
                        name="download"
                        label="Download ${img.name}"
                        href=${buildAttachmentDownloadUrl(img.id)}
                        download=${img.name}
                      ></sl-icon-button>
                      ${this.renderAttachmentMenu(img)}
                    </div>
                  </div>
                `
              )}
            </div>
          `
        : nothing}
      ${previewable.map((file) => this.renderCodePreview(file))}
      ${files.length > 0
        ? html`
            <div class="attachments">
              ${files.map(
                (file) => html`
                  <span class="download-chip-wrap">
                    <a
                      class="download-chip"
                      href=${buildAttachmentDownloadUrl(file.id)}
                      download=${file.name}
                      title="Download ${file.name}"
                    >
                      <sl-icon name="file-earmark-arrow-down"></sl-icon>
                      <span class="file-name">${file.name}</span>
                      <span class="file-size">${formatFileSize(file.size)}</span>
                    </a>
                    ${this.renderAttachmentMenu(file)}
                  </span>
                `
              )}
            </div>
          `
        : nothing}
    `;
  }

  /**
   * Overflow menu on an attachment chip/preview when `hub.attachment_artifacts`
   * is enabled: Save as artifact… (gated on publish rights), Copy reference
   * (`scion://attachment/<id>`), and Download.
   */
  private renderAttachmentMenu(file: AttachmentRefInfo) {
    if (!isFeatureEnabled(ATTACHMENT_ARTIFACTS_FLAG)) return nothing;
    return html`
      <sl-dropdown class="attachment-menu" placement="bottom-end" hoist>
        <sl-icon-button
          slot="trigger"
          class="attachment-menu-trigger"
          name="three-dots-vertical"
          label="Attachment actions for ${file.name}"
        ></sl-icon-button>
        <sl-menu
          @sl-select=${(e: CustomEvent<{ item?: { value?: string } }>) =>
            void this.handleAttachmentMenuSelect(file, e)}
        >
          <sl-menu-item
            class="attachment-save-artifact-item"
            value="save-as-artifact"
            ?disabled=${!this.canPublishArtifacts}
            title=${this.canPublishArtifacts
              ? ''
              : "You don't have permission to publish artifacts"}
          >
            <sl-icon slot="prefix" name="file-earmark-plus"></sl-icon>
            Save as artifact…
          </sl-menu-item>
          <sl-menu-item class="attachment-copy-ref-item" value="copy-ref">
            <sl-icon slot="prefix" name="clipboard"></sl-icon>
            Copy reference
          </sl-menu-item>
          <sl-menu-item class="attachment-download-item" value="download">
            <sl-icon slot="prefix" name="download"></sl-icon>
            Download
          </sl-menu-item>
        </sl-menu>
      </sl-dropdown>
    `;
  }

  private async handleAttachmentMenuSelect(
    file: AttachmentRefInfo,
    e: CustomEvent<{ item?: { value?: string } }>
  ): Promise<void> {
    const action = e.detail?.item?.value;
    if (action === 'save-as-artifact') {
      if (!this.canPublishArtifacts) return;
      this.dispatchEvent(
        new CustomEvent('save-attachment-as-artifact', {
          detail: { attachment: file },
          bubbles: true,
          composed: true,
        })
      );
      return;
    }
    if (action === 'copy-ref') {
      const ok = await copyToClipboard(formatAttachmentRef(file.id));
      if (ok) {
        showToast('Attachment reference copied', 'success');
      } else {
        showCopyFailedToast();
      }
      return;
    }
    if (action === 'download') {
      triggerFileDownload(buildAttachmentDownloadUrl(file.id), file.name);
    }
  }

  /** A short read-only slice of a text attachment, with expand + download. */
  private renderCodePreview(ref: AttachmentRefInfo) {
    const state = this.previews.get(ref.id);
    const isMd = isMarkdownFile(ref.name);
    const showSource = isMd && (this.mdSourceView.get(ref.id) ?? false);

    // Only fade the bottom edge when the file really does run past the slice
    // and we are NOT showing rendered markdown (rendered view scrolls itself).
    const hasText = state?.status === 'ready' && !!state.text;
    const exceedsLimit =
      hasText &&
      (() => {
        let count = 0;
        let pos = -1;
        const text = state.text!;
        while ((pos = text.indexOf('\n', pos + 1)) !== -1) {
          if (++count >= PREVIEW_VISIBLE_LINES) return true;
        }
        return false;
      })();
    const clipped = !isMd && exceedsLimit;
    const sourceClipped = showSource && exceedsLimit;

    return html`
      <div class="attachment-preview" data-id=${ref.id}>
        <div class="preview-header">
          <span class="preview-filename" title=${ref.name}>${ref.name}</span>
          <span class="preview-size">${formatFileSize(ref.size)}</span>
          <div class="preview-actions">
            ${isMd
              ? html`
                  <sl-icon-button
                    name=${showSource ? 'eye' : 'code'}
                    label=${showSource ? 'Preview' : 'Source'}
                    @click=${() => this.toggleMdSource(ref.id)}
                  ></sl-icon-button>
                `
              : nothing}
            ${isMd && showSource
              ? html`
                  <sl-icon-button
                    name=${this.copiedIds.has(ref.id) ? 'check2' : 'clipboard'}
                    label="Copy to clipboard"
                    @click=${() => this.copyAttachmentText(ref.id)}
                  ></sl-icon-button>
                `
              : nothing}
            <sl-icon-button
              name="arrows-angle-expand"
              label="Expand ${ref.name}"
              @click=${() => this.openFullPreview(ref)}
            ></sl-icon-button>
            <sl-icon-button
              name="download"
              label="Download ${ref.name}"
              href=${buildAttachmentDownloadUrl(ref.id)}
              download=${ref.name}
            ></sl-icon-button>
            ${this.renderAttachmentMenu(ref)}
          </div>
        </div>
        ${isMd && !showSource
          ? html`<div class="md-preview-body">${this.renderMdPreviewBody(ref, state)}</div>`
          : html`<div class="preview-body ${clipped || sourceClipped ? 'clipped' : ''}">
              ${this.renderPreviewBody(ref, state)}
            </div>`}
      </div>
    `;
  }

  /** Toggle between rendered and source view for a markdown attachment. */
  private toggleMdSource(id: string): void {
    const next = new Map(this.mdSourceView);
    next.set(id, !(next.get(id) ?? false));
    this.mdSourceView = next;
  }

  /** Copy attachment text to clipboard with brief "Copied!" feedback. */
  private async copyAttachmentText(id: string): Promise<void> {
    const state = this.previews.get(id);
    if (!state || state.status !== 'ready' || !state.text) return;
    if (!(await copyToClipboard(state.text))) {
      showCopyFailedToast();
      return;
    }
    const next = new Set(this.copiedIds);
    next.add(id);
    this.copiedIds = next;
    const existing = this.copyTimers.get(id);
    if (existing) clearTimeout(existing);
    const timer = setTimeout(() => {
      if (!this.isConnected) return;
      const after = new Set(this.copiedIds);
      after.delete(id);
      this.copiedIds = after;
      this.copyTimers.delete(id);
    }, 1500);
    this.copyTimers.set(id, timer);
  }

  /** Rendered markdown body for a markdown attachment preview. */
  private renderMdPreviewBody(_ref: AttachmentRefInfo, state: PreviewState | undefined) {
    if (!state || state.status === 'loading') {
      return html`
        <div class="preview-placeholder">
          <sl-spinner></sl-spinner>
          Loading preview…
        </div>
      `;
    }
    if (state.status === 'error') {
      return html`<div class="preview-placeholder error">${state.error}</div>`;
    }
    return html`<scion-markdown-preview
      .content=${state.text ?? ''}
      same-origin-images
    ></scion-markdown-preview>`;
  }

  /**
   * Editor, spinner or error for the collapsed inline slice, clipped to the
   * first lines — the full-height overlay now lives in the extracted
   * `<scion-chat-file-preview>`, which fetches its own untruncated content.
   */
  private renderPreviewBody(ref: AttachmentRefInfo, state: PreviewState | undefined) {
    if (!state || state.status === 'loading') {
      return html`
        <div class="preview-placeholder">
          <sl-spinner></sl-spinner>
          Loading preview…
        </div>
      `;
    }
    if (state.status === 'error') {
      return html`<div class="preview-placeholder error">${state.error}</div>`;
    }
    const text = state.text ?? '';
    return html`
      <scion-code-editor
        .content=${firstLines(text, PREVIEW_MAX_LINES)}
        language=${getLanguageFromPath(ref.name)}
        readonly
      ></scion-code-editor>
    `;
  }

  /**
   * Full-height overlay for the expanded attachment, when one is open.
   * Loading/error/markdown-toggle/copy/download state all live inside the
   * reusable <scion-chat-file-preview>; this component only owns which
   * attachment is open.
   */
  private renderFullPreview() {
    const target = this.expandedTarget;
    if (!target) return nothing;
    return html`
      <scion-chat-file-preview
        .target=${target}
        .currentUserId=${this.currentUserId}
        ?allowSaveAsArtifact=${true}
        .canPublishArtifacts=${this.canPublishArtifacts}
        @chat-file-preview-close=${() => {
          this.expandedTarget = null;
        }}
      ></scion-chat-file-preview>
    `;
  }

  /**
   * Artifact chips, in the order their references appear in the message
   * text; references attached without appearing in the text follow, in the
   * order the hub returned them (artifact id order for history). A readable
   * artifact shows title · vN · owner; any other shows only "Artifact
   * unavailable", and still opens the preview, which explains it.
   */
  private renderArtifactChips() {
    if (!this.artifactRefs || this.artifactRefs.length === 0) return nothing;
    const refs = orderArtifactRefs(this.artifactRefs, this.body ?? '');
    return html`
      <div class="artifact-chips">
        ${refs.map((r) =>
          r.available
            ? html`<button
                type="button"
                class="artifact-chip"
                title=${r.ref}
                @click=${() => this.openArtifactPreview(r.id, r.seq ?? 0, r.title)}
              >
                <sl-icon name="file-earmark-richtext"></sl-icon>
                <span class="artifact-title">${r.title}</span>
                <span class="artifact-meta"
                  >· v${r.version}${r.ownerName ? html` · ${r.ownerName}` : nothing}</span
                >
              </button>`
            : html`<button
                type="button"
                class="artifact-chip unavailable"
                @click=${() => this.openArtifactPreview(r.id, r.seq ?? 0)}
              >
                <sl-icon name="lock"></sl-icon>
                <span>Artifact unavailable</span>
              </button>`
        )}
      </div>
    `;
  }

  /** Open the in-place preview of an artifact (D23); it loads under the viewer's own access. */
  private openArtifactPreview(id: string, seq: number, title?: string): void {
    this.expandedTarget = { kind: 'artifact', id, seq, name: title || 'Artifact' };
  }

  /** Open the overlay for an attachment; the preview component fetches its own content. */
  private openFullPreview(ref: AttachmentRefInfo): void {
    this.expandedTarget = {
      kind: 'attachment',
      id: ref.id,
      name: ref.name,
      mime: ref.mime,
      size: ref.size,
    };
  }

  private formatTime(): string {
    if (!this.timestamp) return '';
    const formatted = formatInstant(this.timestamp, 'time');
    return formatted || 'Invalid Date';
  }

  /**
   * Full instant plus zone label for the `.msg-time` tooltip (review R1-3,
   * AC4: "sees native chat timestamps in Tokyo time, with a zone label").
   * Low-noise: surfaced as a `title`, not inline text, since every message
   * in a thread shares the same effective zone.
   */
  private formatTimeTitle(): string {
    if (!this.timestamp) return '';
    return formatInstantWithZone(this.timestamp);
  }

  /** Deterministic colour from the sender ID (preferred) or slug/name fallback. */
  private getAvatarColor(): string {
    return hashColor(this.senderId || this.agentSlug || this.sender || '');
  }

  /** Initials derived from the agent slug or sender name. */
  private getInitials(): string {
    return getInitials(this.agentSlug || this.sender || '');
  }

  /** Extract the file basename from a path. */
  private basename(path: string): string {
    const parts = path.split('/');
    return parts[parts.length - 1] || path;
  }
}

declare global {
  interface HTMLElementTagNameMap {
    'scion-chat-message': ScionChatMessage;
  }
}
