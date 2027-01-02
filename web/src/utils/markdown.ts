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
 * Shared markdown rendering utility.
 *
 * Provides a singleton lazy-loaded renderer using marked + DOMPurify.
 * Both the markdown-preview component and the chat components share
 * this instance so the parser is loaded at most once.
 *
 * All rendered HTML is sanitized via DOMPurify. A DOMPurify hook
 * ensures anchors open in a new tab with rel="noopener noreferrer".
 *
 * `renderFragment` and `renderInertFragment` are the one place where rendered
 * markdown becomes markup: the sanitizer parses it once and hands back DOM
 * nodes (`renderInertFragment` before adopting into `document`, `renderFragment`
 * already adopted). Callers change those nodes with DOM calls only and attach
 * or serialize them, so no step after it parses markup again.
 */

import { criticToSentinels, renderCriticSentinels } from './critic.js';
import { parseStrictArtifactHref } from './chat-file-links.js';

/** Options for one render call. */
export interface MarkdownRenderOptions {
  /**
   * Keep only images the page's own origin serves (relative and
   * same-origin URLs, and data: images). Off-origin http(s) images are
   * replaced by links the viewer can open (or plain text if already inside
   * a link or using another scheme), so showing the content makes the
   * viewer's browser fetch nothing from elsewhere.
   */
  sameOriginImagesOnly?: boolean;
  /**
   * Render CriticMarkup marks (utils/critic.ts): insertions as <ins>,
   * deletions as <del>, highlights as <mark> and comments as numbered
   * notes. The marks become elements before sanitizing, so the output is
   * sanitized like any other.
   */
  criticMarks?: boolean;
  /** With criticMarks, the author shown in each comment's note header. */
  criticAuthor?: string;
  /**
   * Enable GFM line breaks (`<br>` for single newlines) for this render call
   * only. Defaults to `false` and never mutates the shared renderer's options.
   */
  breaks?: boolean;
  /**
   * Allow exact `scion://attachment/<36-char-uuid>` URIs in `href` attributes
   * during DOMPurify sanitization. Opt-in for artifact markdown frames only.
   */
  allowScionAttachmentLinks?: boolean;
  /**
   * Allow exact `scion://artifact/<36-char-uuid>[@<seq>]` URIs in `href`
   * attributes of `<a>` elements during DOMPurify sanitization. Opt-in for
   * chat messages only; validated strictly via `parseStrictArtifactHref`.
   */
  allowScionArtifactLinks?: boolean;
}

const DEFAULT_ALLOWED_URI_SOURCE =
  '(?:(?:(?:f|ht)tps?|mailto|tel|callto|sms|cid|xmpp|matrix):|[^a-z]|[a-z+.-]+(?:[^a-z+\\.\\-:]|$))';
const SCION_ATTACHMENT_URI_BRANCH =
  'scion:\\/\\/attachment\\/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$';
const SCION_ARTIFACT_URI_BRANCH =
  'scion:\\/\\/artifact\\/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}(?:@[1-9][0-9]{0,8})?$';

/**
 * DOMPurify's default URI allowlist extended with exact, both-ends-anchored
 * `scion://attachment/<36-char-uuid>` references only.
 */
const SCION_ATTACHMENT_ALLOWED_URI_REGEXP = new RegExp(
  `^(?:${DEFAULT_ALLOWED_URI_SOURCE}|${SCION_ATTACHMENT_URI_BRANCH})`,
  'i'
);

/**
 * DOMPurify's default URI allowlist extended with exact, both-ends-anchored
 * `scion://artifact/<36-char-uuid>[@<seq>]` references only.
 */
const SCION_ARTIFACT_ALLOWED_URI_REGEXP = new RegExp(
  `^(?:${DEFAULT_ALLOWED_URI_SOURCE}|${SCION_ARTIFACT_URI_BRANCH})`,
  'i'
);

/**
 * DOMPurify's default URI allowlist extended with both exact `scion://attachment/`
 * and exact `scion://artifact/` references.
 */
const SCION_BOTH_ALLOWED_URI_REGEXP = new RegExp(
  `^(?:${DEFAULT_ALLOWED_URI_SOURCE}|${SCION_ATTACHMENT_URI_BRANCH}|${SCION_ARTIFACT_URI_BRANCH})`,
  'i'
);

function allowedUriRegexp(options?: MarkdownRenderOptions): RegExp | undefined {
  const att = options?.allowScionAttachmentLinks === true;
  const art = options?.allowScionArtifactLinks === true;
  if (att && art) return SCION_BOTH_ALLOWED_URI_REGEXP;
  if (att) return SCION_ATTACHMENT_ALLOWED_URI_REGEXP;
  if (art) return SCION_ARTIFACT_ALLOWED_URI_REGEXP;
  return undefined;
}

// Strip ASCII controls, JS whitespace (\s includes U+202F, U+FEFF, U+00A0, U+1680,
// U+2000-U+200A, U+2028/2029, U+205F, U+3000), and Unicode format characters
// (\p{Cf} includes U+180E, U+200B-U+200F, U+FEFF, etc.) so strict scion: URI
// checks are independent of DOMPurify's trim()/ATTR_WHITESPACE stripping order.
// eslint-disable-next-line no-control-regex
const URI_STRIP_WS = /[\u0000-\u0020\u007F-\u009F\s\u180E\p{Cf}]/gu;

/** Result of the lazy-loaded renderer. */
export interface MarkdownRenderer {
  /** Renders and sanitizes markdown to an HTML string. */
  render(markdown: string, options?: MarkdownRenderOptions): string;
  /**
   * Renders and sanitizes markdown to nodes owned by this document, parsing
   * the markup exactly once. The sanitizing and image rules are the same as
   * `render`. Change the result with DOM calls only (never by setting markup
   * from strings) and attach it as nodes.
   */
  renderFragment(markdown: string, options?: MarkdownRenderOptions): DocumentFragment;
  /**
   * Renders and sanitizes markdown to nodes in the sanitizer's own inert
   * document, before they are adopted into the page document. Callers can
   * rewrite images or links on the returned nodes (or drop them entirely)
   * before adopting them into `document` or serializing them, with no
   * premature image fetches and no second parse of markup from a string.
   */
  renderInertFragment(markdown: string, options?: MarkdownRenderOptions): DocumentFragment;
}

/**
 * Reports whether an image source is served by the page's own origin:
 * a relative or same-origin URL, or a data: image.
 */
export function isSameOriginImageSrc(src: string, origin: string): boolean {
  const value = src.trim();
  if (value === '') return false;
  if (/^data:image\//i.test(value)) return true;
  try {
    return new URL(value, origin + '/').origin === origin;
  } catch {
    return false;
  }
}

/**
 * Resolves a raw image URL against origin and returns its canonical href
 * when it uses http: or https:; returns null for any other scheme or
 * invalid URL.
 */
function toHttpImageUrl(raw: string, origin: string): string | null {
  const value = raw.trim();
  if (value === '') return null;
  try {
    const parsed = new URL(value, origin + '/');
    if (parsed.protocol === 'http:' || parsed.protocol === 'https:') {
      return parsed.href;
    }
    return null;
  } catch {
    return null;
  }
}

/** Extracts the first URL token from an HTML srcset attribute value. */
function firstSrcsetUrl(srcset: string): string {
  const firstCandidate = (srcset.split(',')[0] ?? '').trim();
  return firstCandidate.split(/\s+/)[0] ?? '';
}

/**
 * Replaces every image in root not served by origin with an openable link
 * (for http(s) URLs not already inside an anchor) or plain text (for other
 * schemes or images nested inside an anchor).
 * Call it before the nodes join the page's document (see toInertFragment).
 */
function dropOffOriginImages(root: DocumentFragment, origin: string): void {
  const doc = root.ownerDocument;
  for (const img of Array.from(root.querySelectorAll('img'))) {
    const src = (img.getAttribute('src') ?? '').trim();
    if (img.hasAttribute('srcset') || !isSameOriginImageSrc(src, origin)) {
      const alt = img.getAttribute('alt') ?? '';
      const candidate = src !== '' ? src : firstSrcsetUrl(img.getAttribute('srcset') ?? '');
      const href = toHttpImageUrl(candidate, origin);
      const label = alt.trim() !== '' ? alt : (href ?? alt);

      if (href !== null && img.closest('a') === null) {
        const link = doc.createElement('a');
        link.setAttribute('href', href);
        link.setAttribute('target', '_blank');
        link.setAttribute('rel', 'noopener noreferrer');
        link.textContent = label;
        img.replaceWith(link);
      } else {
        img.replaceWith(doc.createTextNode(label));
      }
    }
  }
}

let rendererPromise: Promise<MarkdownRenderer> | null = null;

/**
 * Lazily load and return the shared markdown renderer.
 * Both `marked` and `dompurify` are loaded on first call; subsequent
 * calls return the cached promise.
 */
export async function getMarkdownRenderer(): Promise<MarkdownRenderer> {
  if (!rendererPromise) {
    rendererPromise = (async () => {
      const [{ marked }, DOMPurify] = await Promise.all([import('marked'), import('dompurify')]);

      const purify = DOMPurify.default ?? DOMPurify;

      let activeStrictArtifactCheck: { allowAttachmentLinks: boolean } | null = null;

      const enforceStrictScionAttrs = (node: Element): void => {
        if (!activeStrictArtifactCheck || !node.attributes) return;
        const isHtmlAnchor =
          node.tagName === 'A' &&
          (!node.namespaceURI || node.namespaceURI === 'http://www.w3.org/1999/xhtml');
        for (const attr of Array.from(node.attributes)) {
          const normalized = attr.value.trim().replace(URI_STRIP_WS, '').toLowerCase();
          if (!normalized.startsWith('scion:')) continue;
          if (isHtmlAnchor && attr.name.toLowerCase() === 'href') {
            if (parseStrictArtifactHref(attr.value) !== null) continue;
            if (
              activeStrictArtifactCheck.allowAttachmentLinks &&
              /^scion:\/\/attachment\/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(
                attr.value
              )
            ) {
              continue;
            }
          }
          node.removeAttribute(attr.name);
        }
      };

      // Enforce strict scion://artifact href validation on raw attribute values
      // (before DOMPurify trims whitespace or applies /i regex matching) when
      // allowScionArtifactLinks is active for the current sanitize call.
      purify.addHook('beforeSanitizeAttributes', enforceStrictScionAttrs);

      // Re-enforce after DOMPurify's attribute sanitization so no scion:// URI
      // can survive regardless of DOMPurify's internal stripping order, and add
      // target/rel on all anchors.
      purify.addHook('afterSanitizeAttributes', (node: Element) => {
        enforceStrictScionAttrs(node);
        if (node.tagName === 'A') {
          node.setAttribute('target', '_blank');
          node.setAttribute('rel', 'noopener noreferrer');
        }
      });

      // Escape raw HTML tokens so angle-bracket text like <template> is
      // rendered as visible text instead of being interpreted as real HTML
      // elements (which can truncate content — see miller79/scion#10).
      // Also preserve the `no-execute` info-string token on fenced code blocks
      // as `data-no-execute="true"` (design §4.14).
      const escapeHtmlAttr = (s: string): string =>
        s
          .replace(/&/g, '&amp;')
          .replace(/</g, '&lt;')
          .replace(/>/g, '&gt;')
          .replace(/"/g, '&quot;')
          .replace(/'/g, '&#39;');
      marked.use({
        renderer: {
          html({ text }: { text: string }): string {
            return text.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
          },
          code({ text, lang }: { text: string; lang?: string }): string {
            const tokens = (lang ?? '').trim().split(/\s+/).filter(Boolean);
            const firstWord = tokens[0] ?? '';
            const hasNoExecute = tokens.slice(1).some((t) => t.toLowerCase() === 'no-execute');
            const escapedCode = escapeHtmlAttr(text) + (text.length > 0 ? '\n' : '');
            const attrs: string[] = [];
            if (firstWord) {
              attrs.push(`class="language-${escapeHtmlAttr(firstWord)}"`);
            }
            if (hasNoExecute) {
              attrs.push('data-no-execute="true"');
            }
            const attrStr = attrs.length > 0 ? ' ' + attrs.join(' ') : '';
            return `<pre><code${attrStr}>${escapedCode}</code></pre>\n`;
          },
        },
      });

      /** Markdown to unsanitized HTML; only ever handed to the sanitizer. */
      const toRawHtml = (markdown: string, options?: MarkdownRenderOptions): string => {
        const source = options?.criticMarks ? criticToSentinels(markdown) : markdown;
        const rawHtml = marked.parse(source, {
          async: false,
          breaks: options?.breaks === true,
        });
        return options?.criticMarks
          ? renderCriticSentinels(rawHtml, options.criticAuthor)
          : rawHtml;
      };

      /**
       * The single parse: the sanitizer turns the markup into nodes in its
       * own inert document, with the default configuration (the same one
       * `sanitize` uses for strings). The image rule then runs on those
       * nodes while they are still outside the page's document, so the page
       * never loads an image that is then replaced.
       */
      const toInertFragment = (
        markdown: string,
        options?: MarkdownRenderOptions
      ): DocumentFragment => {
        const allowedUri = allowedUriRegexp(options);
        let fragment: DocumentFragment;
        if (options?.allowScionArtifactLinks) {
          activeStrictArtifactCheck = {
            allowAttachmentLinks: options.allowScionAttachmentLinks === true,
          };
        }
        try {
          fragment = purify.sanitize(toRawHtml(markdown, options), {
            RETURN_DOM_FRAGMENT: true,
            ...(allowedUri ? { ALLOWED_URI_REGEXP: allowedUri } : {}),
          });
        } finally {
          activeStrictArtifactCheck = null;
        }
        if (options?.sameOriginImagesOnly) dropOffOriginImages(fragment, window.location.origin);
        return fragment;
      };

      return {
        render(markdown: string, options?: MarkdownRenderOptions): string {
          if (!options?.sameOriginImagesOnly && !options?.allowScionArtifactLinks) {
            const rawHtml = toRawHtml(markdown, options);
            const allowedUri = allowedUriRegexp(options);
            return allowedUri
              ? purify.sanitize(rawHtml, { ALLOWED_URI_REGEXP: allowedUri })
              : purify.sanitize(rawHtml);
          }
          // Serialize from an inert template, so no kept image is requested
          // before the caller shows the result.
          const tpl = document.createElement('template');
          tpl.content.append(toInertFragment(markdown, options));
          return tpl.innerHTML;
        },
        renderFragment(markdown: string, options?: MarkdownRenderOptions): DocumentFragment {
          return document.adoptNode(toInertFragment(markdown, options));
        },
        renderInertFragment(markdown: string, options?: MarkdownRenderOptions): DocumentFragment {
          return toInertFragment(markdown, options);
        },
      };
    })();
  }
  return rendererPromise;
}
