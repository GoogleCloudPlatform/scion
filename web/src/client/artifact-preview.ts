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
 * Builds the document of an artifact's markdown preview frame
 * (.design/artifacts.md, section 8.4, "Preview").
 *
 * The preview is a srcdoc frame sandboxed without allow-scripts whose
 * document carries PREVIEW_CSP, so it loads images from the hub only.
 * Images are pointed at the version's own files:
 *
 * - a relative path resolves against the entry's folder in the version;
 * - an absolute http(s) URL loads the copy the hub fetched when the version
 *   was published, found by comparing the browser's parsed form of the
 *   image URL with that of each remote row's sourceUrl;
 * - a data: image stays as it is;
 * - anything else becomes a placeholder.
 */

import {
  ATTACHMENT_REF_PATTERN,
  CONTAINER_PATH_PATTERN,
  GITHUB_REF_REGEX,
  artifactFileUrl,
  isRecognizedFilePath,
  isRemoteFile,
  parseAttachmentRef,
  parseContainerPath,
} from './artifacts.js';
import type { ArtifactFile, PathLinkTarget } from './artifacts.js';

/** Content-Security-Policy of the preview document. */
export const PREVIEW_CSP = "default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'";

/** Sandbox flags of the preview frame: never allow-scripts. */
export const PREVIEW_SANDBOX = 'allow-same-origin allow-popups allow-popups-to-escape-sandbox';

/** Where an image of the preview comes from. */
export type ImageSource =
  | { kind: 'file'; path: string }
  | { kind: 'remote'; path: string }
  | { kind: 'data' }
  | { kind: 'not-fetched' }
  | { kind: 'failed' }
  | { kind: 'missing' };

/** The parsed form the browser gives an absolute http(s) URL, or null. */
export function parsedHttpUrl(raw: string): string | null {
  try {
    const u = new URL(raw);
    return u.protocol === 'https:' || u.protocol === 'http:' ? u.href : null;
  } catch {
    return null;
  }
}

/**
 * Resolves a relative image path against the entry's folder. Returns the
 * bundle path, or null when the path leaves the bundle, is rooted, or
 * cannot be decoded. A query or fragment is dropped.
 */
export function resolveBundlePath(entryPath: string, src: string): string | null {
  const bare = src.split(/[?#]/, 1)[0] ?? '';
  if (bare === '' || bare.startsWith('/') || bare.startsWith('\\')) return null;
  const parts = entryPath.split('/').slice(0, -1);
  for (const raw of bare.split('/')) {
    let seg: string;
    try {
      seg = decodeURIComponent(raw);
    } catch {
      return null;
    }
    if (seg === '' || seg === '.') continue;
    if (seg === '..') {
      if (parts.length === 0) return null;
      parts.pop();
      continue;
    }
    if (seg.includes('/') || seg.includes('\\')) return null;
    parts.push(seg);
  }
  return parts.length > 0 ? parts.join('/') : null;
}

/** Decides where one image's src points, given the version's files. */
export function imageSource(src: string, entryPath: string, files: ArtifactFile[]): ImageSource {
  // The URL parser drops ASCII tabs and line breaks anywhere in a URL and
  // trims surrounding spaces; read the value the same way.
  const value = src.replace(/[\t\n\r]/g, '').trim();
  if (/^data:image\//i.test(value)) return { kind: 'data' };
  const hasScheme = /^[a-z][a-z0-9+.-]*:/i.test(value) || value.startsWith('//');
  if (hasScheme) {
    const want = parsedHttpUrl(value.startsWith('//') ? `https:${value}` : value);
    if (want === null) return { kind: 'not-fetched' };
    const row = files.find(
      (f) => isRemoteFile(f) && f.sourceUrl && parsedHttpUrl(f.sourceUrl) === want
    );
    if (!row) return { kind: 'not-fetched' };
    return row.fetchStatus === 'ok' ? { kind: 'remote', path: row.path } : { kind: 'failed' };
  }
  const path = resolveBundlePath(entryPath, value);
  if (path === null) return { kind: 'missing' };
  const file = files.find((f) => !isRemoteFile(f) && f.path === path);
  return file ? { kind: 'file', path } : { kind: 'missing' };
}

/** What a link of an artifact's markdown points at. */
export type LinkTarget =
  | { kind: 'external'; href: string }
  | { kind: 'file'; href: string }
  | { kind: 'attachment'; id: string }
  | { kind: 'fragment'; id: string }
  | { kind: 'none' };

/** Event detail emitted when an artifact view or editor opens a preview overlay. */
export type ArtifactPreviewOpenDetail =
  | { kind: 'attachment'; id: string }
  | {
      kind: 'path';
      containerPath: string;
      location: PathLinkTarget;
      name: string;
    };

/** The version a link or image of a markdown entry resolves in. */
export interface ArtifactLinkContext {
  id: string;
  seq: number;
  entryPath: string;
  files: ArtifactFile[];
  /** Home project ID for resolving container file-path links, or empty when unavailable. */
  projectId?: string;
}

/** Schemes a link may keep as written. */
const LINK_SCHEMES = new Set(['http:', 'https:', 'mailto:']);

/**
 * Decides where a link of an artifact's markdown may point, for the
 * preview and the review editor alike:
 *
 * - an http, https or mailto URL is kept (in the form the URL parser gives);
 * - an exact `scion://attachment/<uuid>` reference opens the attachment viewer;
 * - a relative link to a file of the version opens that file;
 * - a #fragment is a target inside the document;
 * - anything else (other schemes, protocol-relative URLs, relative links
 *   to files the version does not have) gets no target and shows as text.
 *
 * The value is read as the URL parser reads it: leading and trailing C0
 * control characters and spaces are stripped, then ASCII tabs and line
 * breaks anywhere are dropped (other whitespace is kept), and the scheme
 * is taken from the parsed URL.
 */
export function artifactLinkTarget(href: string, ctx: ArtifactLinkContext): LinkTarget {
  // eslint-disable-next-line no-control-regex
  const value = href.replace(/^[\u0000- ]+|[\u0000- ]+$/g, '').replace(/[\t\n\r]/g, '');
  if (value === '') return { kind: 'none' };
  if (value.startsWith('#')) {
    return value.length > 1 ? { kind: 'fragment', id: value.slice(1) } : { kind: 'none' };
  }
  if (/^[\\/][\\/]/.test(value)) return { kind: 'none' };
  const attachmentId = parseAttachmentRef(value);
  if (attachmentId !== null) return { kind: 'attachment', id: attachmentId };
  if (/^[a-z][a-z0-9+.-]*:/i.test(value)) {
    try {
      const u = new URL(value);
      if (LINK_SCHEMES.has(u.protocol)) return { kind: 'external', href: u.href };
    } catch {
      // Not a URL the browser would follow.
    }
    return { kind: 'none' };
  }
  const path = resolveBundlePath(ctx.entryPath, value);
  const file =
    path === null ? undefined : ctx.files.find((f) => !isRemoteFile(f) && f.path === path);
  return file
    ? { kind: 'file', href: artifactFileUrl(ctx.id, ctx.seq, file.path) }
    : { kind: 'none' };
}

export const PLACEHOLDER_TEXT: Record<'not-fetched' | 'failed' | 'missing', string> = {
  'not-fetched': 'Image not fetched',
  failed: 'Image could not be fetched',
  missing: 'Image not in this version',
};

type LinkPiece = string | Node;

const EXTERNAL_URI_IN_TEXT = /(?:https?|gs):\/\/[^\s<>"')]+/gi;

function elementsNamed(...names: string[]): (el: Element) => boolean {
  const set = new Set(names);
  return (el) => set.has(el.localName.toLowerCase());
}

function linkifyFragmentTextNodes(
  root: DocumentFragment,
  doc: Document,
  skip: (el: Element) => boolean,
  linkify: (text: string) => LinkPiece[] | null
): void {
  const walker = doc.createTreeWalker(root, NodeFilter.SHOW_ELEMENT | NodeFilter.SHOW_TEXT, {
    acceptNode: (node) => {
      if (node.nodeType !== Node.ELEMENT_NODE) return NodeFilter.FILTER_ACCEPT;
      return skip(node as Element) ? NodeFilter.FILTER_REJECT : NodeFilter.FILTER_SKIP;
    },
  });
  const texts: Text[] = [];
  for (let node = walker.nextNode(); node; node = walker.nextNode()) {
    texts.push(node as Text);
  }
  for (const node of texts) {
    const pieces = linkify(node.data);
    if (!pieces) continue;
    const nodes: Node[] = [];
    for (const p of pieces) {
      if (p === '') continue;
      nodes.push(typeof p === 'string' ? doc.createTextNode(p) : p);
    }
    node.replaceWith(...nodes);
  }
}

function replaceTextMatches(
  text: string,
  pattern: RegExp,
  build: (m: RegExpExecArray) => LinkPiece[] | null
): LinkPiece[] | null {
  const flags = pattern.flags.includes('g') ? pattern.flags : pattern.flags + 'g';
  const re = new RegExp(pattern.source, flags);
  const out: LinkPiece[] = [];
  let cursor = 0;
  let matched = false;
  let m: RegExpExecArray | null;
  let prevIndex = -1;
  while ((m = re.exec(text)) !== null) {
    if (m.index === prevIndex) break;
    prevIndex = m.index;
    const pieces = build(m);
    if (pieces) {
      if (m.index > cursor) out.push(text.slice(cursor, m.index));
      out.push(...pieces);
      cursor = m.index + m[0].length;
      matched = true;
    }
    if (m[0].length === 0) re.lastIndex++;
  }
  if (!matched) return null;
  if (cursor < text.length) out.push(text.slice(cursor));
  return out;
}

function buildAnchor(
  doc: Document,
  attrs: Record<string, string>,
  text: string
): HTMLAnchorElement {
  const a = doc.createElement('a');
  for (const [k, v] of Object.entries(attrs)) {
    a.setAttribute(k, v);
  }
  a.textContent = text;
  return a;
}

function externalUriRanges(text: string): Array<[number, number]> {
  const ranges: Array<[number, number]> = [];
  const re = new RegExp(EXTERNAL_URI_IN_TEXT.source, EXTERNAL_URI_IN_TEXT.flags);
  let m: RegExpExecArray | null;
  while ((m = re.exec(text)) !== null) {
    if (m[0].length === 0) {
      re.lastIndex++;
      continue;
    }
    ranges.push([m.index, m.index + m[0].length]);
  }
  return ranges;
}

/**
 * Points every image of a sanitized inert fragment at the version's files,
 * replacing the rest with placeholders, rewrites links per artifactLinkTarget,
 * and auto-links plain-text attachment references, container paths (when
 * projectId is present), and GitHub shortforms using DOM-only construction.
 * Serializes and returns the rewritten HTML from an inert template without
 * adopting the nodes into the page document or parsing markup from a string.
 */
export function rewriteImages(fragment: DocumentFragment, ctx: ArtifactLinkContext): string {
  const doc = fragment.ownerDocument;
  for (const img of Array.from(fragment.querySelectorAll('img'))) {
    img.removeAttribute('srcset');
    img.removeAttribute('sizes');
    const src = img.getAttribute('src') ?? '';
    const where = imageSource(src, ctx.entryPath, ctx.files);
    if (where.kind === 'file' || where.kind === 'remote') {
      img.setAttribute('src', artifactFileUrl(ctx.id, ctx.seq, where.path, true));
      img.setAttribute('loading', 'lazy');
      continue;
    }
    if (where.kind === 'data') continue;
    const alt = img.getAttribute('alt') ?? '';
    const span = doc.createElement('span');
    span.className = `image-placeholder ${where.kind}`;
    span.textContent = alt
      ? `${PLACEHOLDER_TEXT[where.kind]}: ${alt}`
      : PLACEHOLDER_TEXT[where.kind];
    img.replaceWith(span);
  }
  // Links follow artifactLinkTarget, the rule the review editor uses too.
  // Links open in a new tab (the frame's base target), so a #fragment,
  // which would resolve against the app's own URL, is made plain text.
  for (const a of Array.from(fragment.querySelectorAll('a[href]'))) {
    const target = artifactLinkTarget(a.getAttribute('href') ?? '', ctx);
    if (target.kind === 'external' || target.kind === 'file') {
      a.setAttribute('href', target.href);
    } else if (target.kind === 'attachment') {
      a.setAttribute('href', '#');
      a.removeAttribute('target');
      a.removeAttribute('rel');
      a.classList.add('scion-attachment-link');
      a.setAttribute('data-scion-attachment-id', target.id);
      a.setAttribute('title', 'Open attachment');
    } else {
      a.removeAttribute('href');
    }
  }

  // Auto-link plain-text references using DOM nodes only (matching chat rules):
  // 1. scion://attachment/<uuid> (skip pre, code, a)
  linkifyFragmentTextNodes(fragment, doc, elementsNamed('pre', 'code', 'a'), (text) =>
    replaceTextMatches(text, ATTACHMENT_REF_PATTERN, (m) => [
      buildAnchor(
        doc,
        {
          href: '#',
          class: 'scion-attachment-link',
          'data-scion-attachment-id': m[1].toLowerCase(),
          title: 'Open attachment',
        },
        m[0]
      ),
    ])
  );

  // 2. Container file paths /scion-volumes/... and /workspace/... (skip pre, a;
  //    links inside inline <code> to match chat), only when projectId is present.
  if (ctx.projectId) {
    linkifyFragmentTextNodes(fragment, doc, elementsNamed('pre', 'a'), (text) => {
      const uriRanges = externalUriRanges(text);
      return replaceTextMatches(text, CONTAINER_PATH_PATTERN, (m) => {
        if (uriRanges.some(([start, end]) => m.index >= start && m.index < end)) {
          return null;
        }
        const path = m[0];
        if (!isRecognizedFilePath(path) || parseContainerPath(path) === null) {
          return null;
        }
        return [
          buildAnchor(
            doc,
            {
              href: '#',
              class: 'scion-path-link',
              'data-scion-file-path': path,
              title: `Open ${path}`,
            },
            path
          ),
        ];
      });
    });
  }

  // 3. GitHub shortforms owner/repo#123 (skip pre, code, a)
  linkifyFragmentTextNodes(fragment, doc, elementsNamed('pre', 'code', 'a'), (text) =>
    replaceTextMatches(text, GITHUB_REF_REGEX, (m) => {
      const [, boundary, owner, repo, num] = m;
      const ref = `${owner}/${repo}#${num}`;
      return [
        boundary,
        buildAnchor(
          doc,
          {
            href: `https://github.com/${owner}/${repo}/issues/${num}`,
            target: '_blank',
            rel: 'noopener noreferrer',
            title: `Open ${ref} on GitHub`,
          },
          ref
        ),
      ];
    })
  );

  // Serialize from an inert template, so rewritten images are not requested
  // before the preview frame loads them.
  const tpl = document.createElement('template');
  tpl.content.append(fragment);
  return tpl.innerHTML;
}

/** Colors the preview document takes from the page's theme. */
export interface PreviewTheme {
  colorScheme: string;
  text: string;
  muted: string;
  border: string;
  borderHover: string;
  subtle: string;
  surface: string;
  link: string;
  errorBg: string;
  errorBorder: string;
  errorText: string;
  reviewInsText: string;
  reviewInsBg: string;
  reviewDelText: string;
  reviewDelBg: string;
  reviewHlBg: string;
  reviewNoteText: string;
  reviewNoteBg: string;
  reviewNoteBlockText: string;
  reviewNoteBlockBg: string;
  reviewNoteLine: string;
  /** Root font size inherited from the outer document (e.g. "17.6px" or "100%"). */
  rootFontSize: string;
  fontMono: string;
  radiusSm: string;
  radius: string;
}

const DEFAULT_THEME: PreviewTheme = {
  colorScheme: 'light',
  text: '#1e293b',
  muted: '#64748b',
  border: '#e2e8f0',
  borderHover: '#cbd5e1',
  subtle: '#f8fafc',
  surface: '#ffffff',
  link: '#2563eb',
  errorBg: '#fef2f2',
  errorBorder: '#fca5a5',
  errorText: '#991b1b',
  reviewInsText: '#166534',
  reviewInsBg: '#dcfce7',
  reviewDelText: '#991b1b',
  reviewDelBg: '#fee2e2',
  reviewHlBg: '#fef08a',
  reviewNoteText: '#6d28d9',
  reviewNoteBg: '#ede9fe',
  reviewNoteBlockText: '#4c1d95',
  reviewNoteBlockBg: '#f5f3ff',
  reviewNoteLine: '#8b5cf6',
  rootFontSize: '100%',
  fontMono: "'SF Mono', 'Fira Code', monospace",
  radiusSm: '0.25rem',
  radius: '0.5rem',
};

/** Keeps a CSS value from closing its declaration or the style element. */
function cssValue(v: string, fallback: string): string {
  const t = v.trim();
  return t !== '' && !/[;{}<>\\]/.test(t) ? t : fallback;
}

/**
 * Styles of rendered CriticMarkup (utils/critic.ts): insertions green and
 * underlined, deletions red and struck through, highlights yellow, and
 * comments as numbered notes in a right-hand margin when the frame is wide
 * enough, otherwise as a block under the reference.
 */
function criticCss(t: PreviewTheme): string {
  return `ins.critic-ins{color:${t.reviewInsText};background:${t.reviewInsBg};text-decoration:underline}
del.critic-del{color:${t.reviewDelText};background:${t.reviewDelBg};text-decoration:line-through}
mark.critic-hl{background:${t.reviewHlBg};color:inherit}
sup.critic-ref{font-size:.7em;font-weight:600;color:${t.reviewNoteText};background:${t.reviewNoteBg};border-radius:${t.radiusSm};padding:0 .25em;margin-left:.1em}
.critic-note{display:block;margin:.35em 0 .6em;padding:.4em .6em;font-size:.8125rem;line-height:1.45;color:${t.reviewNoteBlockText};background:${t.reviewNoteBlockBg};border-left:3px solid ${t.reviewNoteLine};border-radius:${t.radiusSm}}
.critic-note-n{font-weight:600;margin-right:.25em}
.critic-side{display:block;margin:0 0 1em;font-size:.8125rem;line-height:1.45;color:${t.muted}}
.critic-side.empty{padding:.75em 1em;border:1px dashed ${t.borderHover};border-radius:${t.radius};text-align:center}
body.notes-margin{padding-right:17rem}
body.notes-margin .critic-note,body.notes-margin .critic-side{float:right;clear:right;width:14rem;margin:0 -16rem .5em 0}`;
}

/** Options of a preview document. */
export interface PreviewOptions {
  /**
   * Lay comment notes out in a right-hand margin. The page decides from
   * its viewport width; without it, notes sit under their reference.
   */
  marginNotes?: boolean;
  /** A short note shown first in the margin (or above the text). */
  sideNote?: string;
  /** Style the side note as an empty-state placeholder. */
  sideNoteEmpty?: boolean;
}

function escapeText(text: string): string {
  return text.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
}

export function previewDocument(
  bodyHtml: string,
  theme: Partial<PreviewTheme> = {},
  options: PreviewOptions = {}
): string {
  const t = { ...DEFAULT_THEME };
  for (const k of Object.keys(DEFAULT_THEME) as (keyof PreviewTheme)[]) {
    if (theme[k] !== undefined) t[k] = cssValue(theme[k]!, DEFAULT_THEME[k]);
  }
  t.colorScheme = t.colorScheme === 'dark' ? 'dark' : 'light';
  return `<!doctype html><html><head><meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="${PREVIEW_CSP}">
<base target="_blank">
<style>
html{font-size:${t.rootFontSize}}
html,body{margin:0;color-scheme:${t.colorScheme};background:${t.surface};color:${t.text}}
body{padding:1.5rem 2rem;font:0.9375rem/1.7 system-ui,-apple-system,'Segoe UI',sans-serif;overflow-wrap:break-word}
h1,h2,h3,h4,h5,h6{margin:1.5em 0 .5em;font-weight:600;line-height:1.3}
body>:first-child{margin-top:0}
h1{font-size:1.75rem;border-bottom:1px solid ${t.border};padding-bottom:.3em}
h2{font-size:1.375rem;border-bottom:1px solid ${t.border};padding-bottom:.3em}
h3{font-size:1.125rem}h4{font-size:1rem}
p{margin:0 0 1em}
a{color:${t.link};text-decoration:none}a:hover{text-decoration:underline}
code{font-family:${t.fontMono};font-size:.85em;background:${t.subtle};padding:.15em .35em;border-radius:${t.radiusSm};border:1px solid ${t.border}}
pre{background:${t.subtle};border:1px solid ${t.border};border-radius:${t.radius};padding:1rem;overflow-x:auto;margin:0 0 1em}
pre code{background:none;border:none;padding:0;font-size:.8125rem}
blockquote{border-left:4px solid ${t.border};margin:0 0 1em;padding:.5em 1em;color:${t.muted};background:${t.subtle}}
ul,ol{margin:0 0 1em;padding-left:1.5em}li{margin-bottom:.25em}
table{border-collapse:collapse;width:100%;margin:0 0 1em}
th,td{border:1px solid ${t.border};padding:.5em .75em;text-align:left}th{background:${t.subtle};font-weight:600}
hr{border:none;border-top:1px solid ${t.border};margin:1.5em 0}
img{max-width:100%;height:auto}
.image-placeholder{display:inline-block;padding:.2em .5em;border:1px dashed ${t.border};border-radius:${t.radiusSm};color:${t.muted};background:${t.subtle};font-size:.8125rem}
.image-placeholder.failed{border-color:${t.errorBorder};color:${t.errorText};background:${t.errorBg}}
${criticCss(t)}
</style></head><body${options.marginNotes ? ' class="notes-margin"' : ''}>${
    options.sideNote
      ? `<aside class="critic-side${options.sideNoteEmpty ? ' empty' : ''}">${escapeText(options.sideNote)}</aside>`
      : ''
  }${bodyHtml}</body></html>`;
}
