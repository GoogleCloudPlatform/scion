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
 * Trusted Types coverage for Shoelace's `<sl-icon>` component (ptone/scion#6367).
 *
 * Shoelace 2.x's `SlIcon.prototype.resolveIcon` parses fetched SVG markup via
 * `div.innerHTML = text` and `DOMParser.parseFromString(svg.outerHTML, 'text/html')`
 * using plain strings, triggering `require-trusted-types-for 'script'` violations
 * (and breaking icons under enforcing browsers).
 *
 * Instead of registering a broad `default` Trusted Types policy that would weaken
 * page-wide enforcement, this module patches `SlIcon.prototype.setIcon` and
 * `resolveIcon` to parse icon SVGs once via a private, named Trusted Types policy
 * (`scion-shoelace-icon`) into an inert `DOMParser` document, strip any active or
 * non-allowlisted SVG content in place, and adopt the sanitized `<svg>` element.
 */

import { html, type HTMLTemplateResult } from 'lit';
import { isTemplateResult } from 'lit/directive-helpers.js';
import SlIcon from '@shoelace-style/shoelace/dist/components/icon/icon.js';
import {
  getIconLibrary,
  type IconLibrary,
} from '@shoelace-style/shoelace/dist/components/icon/library.js';

interface TrustedHTMLValue {
  readonly toString: () => string;
}

interface TrustedTypePolicyLike {
  createHTML(input: string): TrustedHTMLValue;
}

interface TrustedTypePolicyFactoryLike {
  createPolicy(
    name: string,
    rules: { createHTML: (input: string) => string }
  ): TrustedTypePolicyLike;
}

type ResolvedIcon =
  | SVGElement
  | HTMLTemplateResult
  | typeof CACHEABLE_ERROR
  | typeof RETRYABLE_ERROR;

interface SlIconInternals {
  library: string;
  initialRender: boolean;
  svg: SVGElement | HTMLTemplateResult | null;
  readonly updateComplete: Promise<boolean>;
  readonly shadowRoot: ShadowRoot | null;
  emit(name: string): CustomEvent;
  getIconSource(): { url: string | undefined; fromLibrary: boolean };
  resolveIcon(url: string, library?: IconLibrary): Promise<ResolvedIcon>;
  setIcon(): Promise<void>;
}

// If pkg/hub/web_csp.go adds a `trusted-types` allowlist directive, it must
// include this policy name or createPolicy() will throw and icons will fail.
const TRUSTED_TYPES_POLICY_NAME = 'scion-shoelace-icon';
const CACHEABLE_ERROR = Symbol('scion-shoelace-icon-cacheable-error');
const RETRYABLE_ERROR = Symbol('scion-shoelace-icon-retryable-error');

/** Static vector elements permitted in sanitized Shoelace icon SVGs. */
const ALLOWED_SVG_TAGS = new Set([
  'svg',
  'g',
  'path',
  'circle',
  'ellipse',
  'rect',
  'line',
  'polyline',
  'polygon',
  'defs',
  'clippath',
  'title',
  'desc',
  'lineargradient',
  'radialgradient',
  'stop',
  'mask',
]);

/** Attributes stripped unconditionally from parsed icon SVGs. */
const DISALLOWED_ATTRS = new Set([
  'href',
  'xlink:href',
  'src',
  'srcdoc',
  'action',
  'formaction',
  'style',
]);

let installed = false;
let parser: DOMParser | undefined;
let iconPolicy: TrustedTypePolicyLike | null | undefined;
const iconCache = new Map<string, Promise<ResolvedIcon>>();

function getIconPolicy(): TrustedTypePolicyLike | null {
  if (iconPolicy !== undefined) return iconPolicy;
  const tt = (globalThis as unknown as { trustedTypes?: TrustedTypePolicyFactoryLike })
    .trustedTypes;
  if (tt && typeof tt.createPolicy === 'function') {
    iconPolicy = tt.createPolicy(TRUSTED_TYPES_POLICY_NAME, {
      createHTML: (input: string) => input,
    });
  } else {
    iconPolicy = null;
  }
  return iconPolicy;
}

/**
 * Removes any non-allowlisted elements and active/event/URL attributes from a
 * parsed `<svg>` tree in place before it is adopted into the live document.
 */
function sanitizeSvgElement(root: Element): void {
  const walk = (el: Element): void => {
    for (const attr of Array.from(el.attributes)) {
      const name = attr.name.toLowerCase();
      if (name.startsWith('on') || DISALLOWED_ATTRS.has(name)) {
        el.removeAttribute(attr.name);
      }
    }
    for (const child of Array.from(el.children)) {
      if (!ALLOWED_SVG_TAGS.has(child.tagName.toLowerCase())) {
        child.remove();
        continue;
      }
      walk(child);
    }
  };
  walk(root);
}

/**
 * Parses an SVG string into a sanitized `<svg part="svg">` element using the
 * named `scion-shoelace-icon` Trusted Types policy (one `DOMParser` pass, no
 * `innerHTML`). Uses `'text/html'` so Shoelace `system` library icons that omit
 * `xmlns` still parse in the SVG namespace.
 */
function parseSanitizedSvg(rawMarkup: string): SVGElement | null {
  if (!parser) parser = new DOMParser();
  const policy = getIconPolicy();
  const payload = policy ? (policy.createHTML(rawMarkup) as unknown as string) : rawMarkup;
  const doc = parser.parseFromString(payload, 'text/html');
  const first = doc.body.firstElementChild;
  if (!first || first.tagName.toLowerCase() !== 'svg') {
    return null;
  }
  sanitizeSvgElement(first);
  if (first.part) {
    first.part.add('svg');
  } else {
    const existing = first.getAttribute('part');
    first.setAttribute('part', existing ? `${existing} svg` : 'svg');
  }
  return document.adoptNode(first) as SVGElement;
}

async function resolveTrustedIcon(
  this: SlIconInternals,
  url: string,
  library?: IconLibrary
): Promise<ResolvedIcon> {
  if (library?.spriteSheet) {
    this.svg = html`<svg part="svg">
      <use part="use" href="${url}"></use>
    </svg>`;
    return this.svg;
  }

  let fileData: Response;
  try {
    // Static Shoelace SVG icon asset (or data:image/svg+xml system icon), not a Hub API call.
    // eslint-disable-next-line no-restricted-globals
    fileData = await fetch(url, { mode: 'cors' });
    if (!fileData.ok) {
      return fileData.status === 410 ? CACHEABLE_ERROR : RETRYABLE_ERROR;
    }
  } catch {
    return RETRYABLE_ERROR;
  }

  try {
    const svgEl = parseSanitizedSvg(await fileData.text());
    return svgEl ?? CACHEABLE_ERROR;
  } catch {
    return CACHEABLE_ERROR;
  }
}

async function setTrustedIcon(this: SlIconInternals): Promise<void> {
  const { url, fromLibrary } = this.getIconSource();
  const library = fromLibrary ? getIconLibrary(this.library) : undefined;

  if (!url) {
    this.svg = null;
    return;
  }

  let iconResolver = iconCache.get(url);
  if (!iconResolver) {
    iconResolver = this.resolveIcon(url, library);
    iconCache.set(url, iconResolver);
  }

  if (!this.initialRender) {
    return;
  }

  const svg = await iconResolver;
  if (svg === RETRYABLE_ERROR) {
    iconCache.delete(url);
  }
  if (url !== this.getIconSource().url) {
    return;
  }

  if (isTemplateResult(svg)) {
    this.svg = svg;
    if (library) {
      await this.updateComplete;
      const shadowSVG = this.shadowRoot?.querySelector<SVGElement>("[part='svg']");
      if (typeof library.mutator === 'function' && shadowSVG) {
        library.mutator(shadowSVG);
      }
    }
    return;
  }

  switch (svg) {
    case RETRYABLE_ERROR:
    case CACHEABLE_ERROR:
      this.svg = null;
      this.emit('sl-error');
      break;
    default:
      this.svg = svg.cloneNode(true) as SVGElement;
      library?.mutator?.(this.svg);
      this.emit('sl-load');
  }
}

/**
 * Installs the Trusted Types-safe icon resolver onto `SlIcon.prototype`.
 * Idempotent: safe to call multiple times.
 */
export function installTrustedShoelaceIcons(): void {
  if (installed) return;
  installed = true;
  const proto = SlIcon.prototype as unknown as SlIconInternals;
  proto.resolveIcon = resolveTrustedIcon;
  proto.setIcon = setTrustedIcon;
}

/** Clears the cached icon promises (for unit tests). */
export function clearTrustedShoelaceIconCacheForTest(): void {
  iconCache.clear();
}

/** Exposes `sanitizeSvgElement` directly for unit tests. */
export function sanitizeSvgElementForTest(root: Element): void {
  sanitizeSvgElement(root);
}
