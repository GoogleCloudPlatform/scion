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
 * Parent-side scion.review.v1 MessageChannel bridge for sandboxed HTML
 * artifact iframes (ptone/scion#11659, design §3).
 */

export const HTML_REVIEW_PROTOCOL = 'scion.review.v1';
const MAX_MESSAGE_BYTES = 32 * 1024;
// visibleLayout carries a full viewport snapshot (up to MAX_RECTS rects across
// tags/blocks/lines and MAX_LAYOUT_TEXT_CHARS chars), whose conservative
// structured-clone estimate exceeds 32 KiB on dense tables while still fitting
// well inside a dedicated bounded budget.
const MAX_VISIBLE_LAYOUT_MESSAGE_BYTES = 96 * 1024;
const MAX_RECTS = 100;
const MAX_PATH_DEPTH = 64;
const MAX_QUOTE_SCALARS = 1024;
const MAX_CONTEXT_SCALARS = 32;
const MAX_MESSAGES_PER_SEC = 30;
const MAX_CAPABILITIES = 32;
const MAX_LAYOUT_TAGS = 64;
const MAX_LAYOUT_BLOCKS = 48;
const MAX_LAYOUT_AMBIGUOUS = 32;
const MAX_LAYOUT_TEXT_CHARS = 12288;
const CAPABILITY_TOKEN_RE = /^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$/;
const REVIEW_TAG_RE = /^[A-Za-z][A-Za-z0-9_-]{0,63}$/;

export type HTMLReviewThemeChoice = 'system' | 'light' | 'dark';
export type HTMLHighlightStyle = 'durable' | 'local' | 'untagged';

export interface HTMLHighlightRect {
  x: number;
  y: number;
  width: number;
  height: number;
}

export interface HTMLSelectionPoint {
  x: number;
  y: number;
}

export interface HTMLSelectionEvent {
  selectionKind: 'element';
  file: string;
  tag: string;
  excerpt: string;
  rects: HTMLHighlightRect[];
  elementPath?: number[] | undefined;
  point?: HTMLSelectionPoint | undefined;
  nearestTag?: string | undefined;
  nearestTagExcerpt?: string | undefined;
}

export interface HTMLTextSelectionEvent {
  cleared?: boolean | undefined;
  tooLong?: boolean | undefined;
  multiBlock?: boolean | undefined;
  scalarLength?: number | undefined;
  file?: string | undefined;
  elementPath?: number[] | undefined;
  quote?: string | undefined;
  prefix?: string | undefined;
  suffix?: string | undefined;
  startOffset?: number | undefined;
  endOffset?: number | undefined;
  nearestTag?: string | undefined;
  excerpt?: string | undefined;
  rects: HTMLHighlightRect[];
  anchorRect?: HTMLHighlightRect | undefined;
}

export interface HTMLGeometryEvent {
  tag: string;
  file?: string | undefined;
  rects: HTMLHighlightRect[];
  missing?: boolean | undefined;
  ambiguous?: boolean | undefined;
  verifiedText?: string | undefined;
  highlightStyle?: HTMLHighlightStyle | undefined;
}

export interface HTMLBlockTextEvent {
  tag: string;
  file?: string | undefined;
  text: string;
  rects: HTMLHighlightRect[];
  missing?: boolean | undefined;
  ambiguous?: boolean | undefined;
}

export interface HTMLLocateRequest {
  tag?: string | undefined;
  elementPath?: number[] | undefined;
  startOffset?: number | undefined;
  endOffset?: number | undefined;
  scrollIntoView?: boolean | undefined;
}

export interface HTMLVisibleLayoutLine {
  start: number;
  end: number;
  x: number;
  y: number;
  width: number;
  height: number;
}

export interface HTMLVisibleLayoutTag {
  tag: string;
  rect: HTMLHighlightRect;
  elementPath?: number[] | undefined;
}

export interface HTMLVisibleLayoutBlock {
  elementPath: number[];
  rect: HTMLHighlightRect;
  tag?: string | undefined;
  nearestTag?: string | undefined;
  text?: string | undefined;
  lines?: HTMLVisibleLayoutLine[] | undefined;
}

export interface HTMLVisibleLayoutEvent {
  file: string;
  tags: HTMLVisibleLayoutTag[];
  blocks: HTMLVisibleLayoutBlock[];
  ambiguousTags: string[];
}

export interface HTMLReviewBridgeCallbacks {
  onReady?: (file: string, capabilities: string[]) => void;
  onSelection?: (sel: HTMLSelectionEvent) => void;
  onTextSelection?: (sel: HTMLTextSelectionEvent) => void;
  onGeometry?: (geom: HTMLGeometryEvent) => void;
  onBlockText?: (ev: HTMLBlockTextEvent) => void;
  onVisibleLayout?: (ev: HTMLVisibleLayoutEvent) => void;
  onVisibleLayoutRejected?: (reason: 'budget' | 'invalid') => void;
  onCancelled?: () => void;
}

const HOST_TO_KIT_TOKEN_MAP: ReadonlyArray<readonly [string, string]> = [
  ['--scion-surface', '--scion-surface'],
  ['--scion-bg', '--scion-surface-subtle'],
  ['--scion-text', '--scion-text'],
  ['--scion-text-secondary', '--scion-text-secondary'],
  ['--scion-border', '--scion-divider'],
  ['--scion-primary', '--scion-accent'],
  ['--scion-primary-tint', '--scion-selection-fill'],
];

function randomMountId(): string {
  const bytes = new Uint8Array(16);
  if (typeof crypto !== 'undefined' && typeof crypto.getRandomValues === 'function') {
    crypto.getRandomValues(bytes);
  } else {
    for (let i = 0; i < bytes.length; i++) {
      bytes[i] = Math.floor(Math.random() * 256);
    }
  }
  return Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
}

/** Resolve current host color scheme mirroring artifact-markdown-frame.ts. */
export function resolveHostColorScheme(): 'light' | 'dark' {
  if (typeof document !== 'undefined') {
    const root = document.documentElement;
    const dt = root.getAttribute('data-theme');
    if (
      dt === 'dark' ||
      root.classList.contains('dark') ||
      root.classList.contains('sl-theme-dark')
    ) {
      return 'dark';
    }
    if (
      dt === 'light' ||
      root.classList.contains('light') ||
      root.classList.contains('sl-theme-light')
    ) {
      return 'light';
    }
  }
  if (typeof window !== 'undefined' && typeof window.matchMedia === 'function') {
    return window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light';
  }
  return 'light';
}

/**
 * Resolves the allowlisted semantic CSS tokens to pass to the sandboxed helper.
 * When `resolved` matches the active host scheme, live computed Scion tokens are
 * forwarded; otherwise returns an empty map so the kit's own light/dark CSS
 * rules for `data-scion-theme` apply without hardcoded hex literals.
 */
export function resolveHostThemeTokens(resolved: 'light' | 'dark'): Record<string, string> {
  const out: Record<string, string> = {};
  if (
    typeof document !== 'undefined' &&
    typeof window !== 'undefined' &&
    typeof window.getComputedStyle === 'function' &&
    resolveHostColorScheme() === resolved
  ) {
    const cs = window.getComputedStyle(document.documentElement);
    for (const [hostProp, kitProp] of HOST_TO_KIT_TOKEN_MAP) {
      const val = cs.getPropertyValue(hostProp).trim();
      if (val && val.length <= 64 && !hasControlOrFormat(val)) {
        out[kitProp] = val;
      }
    }
  }
  return out;
}

/**
 * Computes the unique half-open Unicode scalar range [startOffset, endOffset)
 * of `quote` inside `blockText`, using `prefix` and `suffix` to disambiguate
 * repeated occurrences. Returns null if the quote is absent or ambiguous.
 */
export function findQuoteInBlockText(
  blockText: string,
  quote: string,
  prefix = '',
  suffix = ''
): { startOffset: number; endOffset: number } | null {
  if (!blockText || !quote) return null;
  const textChars = Array.from(blockText);
  const quoteChars = Array.from(quote);
  const prefixChars = Array.from(prefix);
  const suffixChars = Array.from(suffix);
  const qLen = quoteChars.length;
  if (qLen === 0 || qLen > textChars.length) return null;

  const matches: number[] = [];
  for (let i = 0; i <= textChars.length - qLen; i++) {
    let ok = true;
    for (let j = 0; j < qLen; j++) {
      if (textChars[i + j] !== quoteChars[j]) {
        ok = false;
        break;
      }
    }
    if (ok) {
      matches.push(i);
    }
  }
  if (matches.length === 0) return null;
  if (matches.length === 1) {
    return { startOffset: matches[0], endOffset: matches[0] + qLen };
  }

  // Disambiguate repeated quotes using exact prefix/suffix context.
  const scored = matches.filter((idx) => {
    const pLen = prefixChars.length;
    const sLen = suffixChars.length;
    let prefixOk = true;
    if (pLen > 0) {
      if (idx < pLen) {
        prefixOk = false;
      } else {
        for (let k = 0; k < pLen; k++) {
          if (textChars[idx - pLen + k] !== prefixChars[k]) {
            prefixOk = false;
            break;
          }
        }
      }
    }
    let suffixOk = true;
    if (sLen > 0) {
      if (idx + qLen + sLen > textChars.length) {
        suffixOk = false;
      } else {
        for (let k = 0; k < sLen; k++) {
          if (textChars[idx + qLen + k] !== suffixChars[k]) {
            suffixOk = false;
            break;
          }
        }
      }
    }
    return prefixOk && suffixOk;
  });

  if (scored.length === 1) {
    return { startOffset: scored[0], endOffset: scored[0] + qLen };
  }
  return null;
}

/**
 * Computes bounded overlay coordinates for the floating Add comment button
 * near a settled text selection rect, clear of selected text and clamped inside
 * the iframe viewport. Returns null if frame bounds are too small (toolbar fallback).
 */
export function clampFloatingButtonPosition(
  anchorRect: HTMLHighlightRect,
  frameWidth: number,
  frameHeight: number,
  btnWidth = 132,
  btnHeight = 32,
  margin = 8
): { left: number; top: number } | null {
  if (
    !Number.isFinite(frameWidth) ||
    !Number.isFinite(frameHeight) ||
    frameWidth < btnWidth + margin * 2 ||
    frameHeight < btnHeight + margin * 2
  ) {
    return null;
  }
  // Prefer directly below the selection rect; if out of room, place above.
  let top = anchorRect.y + anchorRect.height + margin;
  if (top + btnHeight > frameHeight - margin) {
    top = anchorRect.y - btnHeight - margin;
  }
  top = Math.max(margin, Math.min(frameHeight - btnHeight - margin, top));

  const preferredLeft = anchorRect.x + anchorRect.width - btnWidth;
  const left = Math.max(margin, Math.min(frameWidth - btnWidth - margin, preferredLeft));
  return { left: Math.round(left), top: Math.round(top) };
}

function sanitizeRect(raw: unknown): HTMLHighlightRect | undefined {
  if (!raw || typeof raw !== 'object') return undefined;
  const r = raw as Record<string, unknown>;
  const x = Number(r.x);
  const y = Number(r.y);
  const width = Number(r.width);
  const height = Number(r.height);
  if (
    !Number.isFinite(x) ||
    !Number.isFinite(y) ||
    !Number.isFinite(width) ||
    !Number.isFinite(height) ||
    width < 0 ||
    height < 0
  ) {
    return undefined;
  }
  return { x, y, width, height };
}

function sanitizeRects(raw: unknown): HTMLHighlightRect[] {
  if (!Array.isArray(raw)) return [];
  const out: HTMLHighlightRect[] = [];
  const limit = Math.min(raw.length, MAX_RECTS);
  for (let i = 0; i < limit; i++) {
    const r = sanitizeRect(raw[i]);
    if (r) out.push(r);
  }
  return out;
}

function sanitizeElementPath(raw: unknown): number[] | undefined {
  if (!Array.isArray(raw)) return undefined;
  if (raw.length > MAX_PATH_DEPTH) return undefined;
  const out: number[] = [];
  for (let i = 0; i < raw.length; i++) {
    const n: unknown = raw[i];
    if (typeof n !== 'number' || !Number.isInteger(n) || n < 0 || n > 100000) {
      return undefined;
    }
    out.push(n);
  }
  return out;
}

function sanitizePoint(raw: unknown): HTMLSelectionPoint | undefined {
  if (!raw || typeof raw !== 'object') return undefined;
  const p = raw as Record<string, unknown>;
  const x = Number(p.x);
  const y = Number(p.y);
  if (!Number.isFinite(x) || !Number.isFinite(y) || x < 0 || x > 1 || y < 0 || y > 1) {
    return undefined;
  }
  return { x, y };
}

const FORBIDDEN_KEYS = new Set(['__proto__', 'constructor', 'prototype']);
const CONTROL_OR_FORMAT_RE = /[\p{Cc}\p{Cf}]/u;
const CONTROL_OR_FORMAT_GLOBAL_RE = /[\p{Cc}\p{Cf}]/gu;

function hasControlOrFormat(value: string): boolean {
  return CONTROL_OR_FORMAT_RE.test(value);
}

/**
 * Strips Unicode control (\p{Cc}) and format/bidi (\p{Cf}) characters from
 * untrusted frame-derived display strings while normalizing line breaks and
 * tabs to spaces.
 */
export function cleanFrameDisplayText(raw: string, maxLen = 512): string {
  const cleaned = raw
    .replace(/\r\n?/g, ' ')
    .replace(/[\t\n]/g, ' ')
    .replace(CONTROL_OR_FORMAT_GLOBAL_RE, '')
    .replace(/ {2,}/g, ' ')
    .trim();
  return cleaned.slice(0, maxLen);
}

const ALLOWED_FIELDS: ReadonlyMap<string, ReadonlySet<string>> = new Map<
  string,
  ReadonlySet<string>
>([
  ['ready', new Set(['protocol', 'mountId', 'generation', 'type', 'file', 'capabilities'])],
  [
    'selection',
    new Set([
      'protocol',
      'mountId',
      'generation',
      'type',
      'selectionKind',
      'file',
      'tag',
      'excerpt',
      'rects',
      'elementPath',
      'point',
      'nearestTag',
      'nearestTagExcerpt',
    ]),
  ],
  [
    'textSelection',
    new Set([
      'protocol',
      'mountId',
      'generation',
      'type',
      'cleared',
      'tooLong',
      'multiBlock',
      'scalarLength',
      'file',
      'elementPath',
      'quote',
      'prefix',
      'suffix',
      'startOffset',
      'endOffset',
      'nearestTag',
      'excerpt',
      'rects',
      'anchorRect',
    ]),
  ],
  [
    'geometry',
    new Set([
      'protocol',
      'mountId',
      'generation',
      'type',
      'tag',
      'file',
      'rects',
      'missing',
      'ambiguous',
      'verifiedText',
      'highlightStyle',
    ]),
  ],
  [
    'blockText',
    new Set([
      'protocol',
      'mountId',
      'generation',
      'type',
      'tag',
      'file',
      'text',
      'rects',
      'missing',
      'ambiguous',
    ]),
  ],
  [
    'visibleLayout',
    new Set([
      'protocol',
      'mountId',
      'generation',
      'type',
      'file',
      'tags',
      'blocks',
      'ambiguousTags',
    ]),
  ],
  ['cancelled', new Set(['protocol', 'mountId', 'generation', 'type'])],
]);

const LAYOUT_TAG_FIELDS = new Set(['tag', 'rect', 'elementPath']);
const LAYOUT_BLOCK_FIELDS = new Set(['elementPath', 'rect', 'tag', 'nearestTag', 'text', 'lines']);
const LAYOUT_LINE_FIELDS = new Set(['start', 'end', 'x', 'y', 'width', 'height']);

function hasOnlyAllowedKeys(obj: Record<string, unknown>, allowed: ReadonlySet<string>): boolean {
  for (const k of Object.keys(obj)) {
    if (FORBIDDEN_KEYS.has(k) || !allowed.has(k)) return false;
  }
  return true;
}

function isValidReviewTag(raw: unknown): raw is string {
  return typeof raw === 'string' && !hasControlOrFormat(raw) && REVIEW_TAG_RE.test(raw);
}

function isPlainObject(v: unknown): v is Record<string, unknown> {
  if (typeof v !== 'object' || v === null) return false;
  const proto: unknown = Object.getPrototypeOf(v);
  return proto === Object.prototype || proto === null;
}

/**
 * SEC-2: Bounded-depth, cycle-safe byte-budget measure without JSON.stringify
 * on raw untrusted structured-clone payloads. Rejects non-plain objects,
 * prototype keys, cycles, and payloads exceeding the message byte budget.
 */
function measureAllowedPayload(
  val: unknown,
  depth: number,
  seen: Set<object>,
  budget: { remaining: number }
): boolean {
  if (depth > 5 || budget.remaining < 0) return false;
  if (val === null || val === undefined || typeof val === 'boolean') {
    budget.remaining -= 8;
    return budget.remaining >= 0;
  }
  if (typeof val === 'number') {
    budget.remaining -= 16;
    return budget.remaining >= 0;
  }
  if (typeof val === 'string') {
    budget.remaining -= val.length * 2 + 4;
    return budget.remaining >= 0;
  }
  if (Array.isArray(val)) {
    if (seen.has(val) || val.length > MAX_RECTS) return false;
    seen.add(val);
    budget.remaining -= 8;
    for (let i = 0; i < val.length; i++) {
      if (!(i in val)) {
        seen.delete(val);
        return false;
      }
      if (!measureAllowedPayload(val[i], depth + 1, seen, budget)) {
        seen.delete(val);
        return false;
      }
    }
    seen.delete(val);
    return true;
  }
  if (isPlainObject(val)) {
    if (seen.has(val)) return false;
    seen.add(val);
    const keys = Object.keys(val);
    if (keys.length > 20) {
      seen.delete(val);
      return false;
    }
    for (const k of keys) {
      if (FORBIDDEN_KEYS.has(k)) {
        seen.delete(val);
        return false;
      }
      budget.remaining -= k.length * 2 + 8;
      if (budget.remaining < 0) {
        seen.delete(val);
        return false;
      }
      if (!measureAllowedPayload(val[k], depth + 1, seen, budget)) {
        seen.delete(val);
        return false;
      }
    }
    seen.delete(val);
    return true;
  }
  return false;
}

export class HTMLReviewBridge {
  private port: MessagePort | null = null;
  private ownsPort = true;
  private mountId = '';
  private generation = 0;
  private allowedFiles = new Set<string>();
  private callbacks: HTMLReviewBridgeCallbacks;
  private msgWindowStart = 0;
  private msgCount = 0;
  private themeChoice: HTMLReviewThemeChoice = 'system';
  private themeObserver: MutationObserver | null = null;
  private colorSchemeMql: MediaQueryList | null = null;
  private onMqlChange: (() => void) | null = null;

  constructor(callbacks: HTMLReviewBridgeCallbacks) {
    this.callbacks = callbacks;
  }

  setAllowedFiles(files: Iterable<string>): void {
    this.allowedFiles = new Set(files);
  }

  /** Establishes a fresh MessageChannel to iframe.contentWindow. */
  attach(iframe: HTMLIFrameElement, themeChoice: HTMLReviewThemeChoice = 'system'): boolean {
    this.detachPort();
    const win = iframe.contentWindow;
    if (!win || typeof MessageChannel === 'undefined') {
      return false;
    }
    this.themeChoice = themeChoice;
    this.mountId = randomMountId();
    this.generation += 1;

    const channel = new MessageChannel();
    this.ownsPort = true;
    this.port = channel.port1;
    this.port.onmessage = (e: MessageEvent): void => this.handleMessage(e);
    this.port.start();

    const resolvedTheme = themeChoice === 'system' ? resolveHostColorScheme() : themeChoice;
    const tokens = resolveHostThemeTokens(resolvedTheme);

    // Opaque sandboxed iframe has origin "null", requiring wildcard targetOrigin
    // for bootstrap only; all subsequent messages travel over the private MessagePort.
    win.postMessage(
      {
        type: `${HTML_REVIEW_PROTOCOL}:bootstrap`,
        mountId: this.mountId,
        generation: this.generation,
        theme: resolvedTheme,
        tokens,
      },
      '*',
      [channel.port2]
    );
    this.observeHostTheme();
    return true;
  }

  /**
   * Binds the review parser to a MessagePort owned by an outer scion.app.v1
   * bridge without replacing bootstrap or adding fields to flat scion.review.v1
   * envelopes. Destroying this bridge sends disable without closing the shared port.
   */
  attachSharedPort(
    port: MessagePort,
    mountId: string,
    generation: number,
    themeChoice: HTMLReviewThemeChoice = 'system'
  ): void {
    this.detachPort();
    this.ownsPort = false;
    this.port = port;
    this.mountId = mountId;
    this.generation = generation;
    this.themeChoice = themeChoice;
  }

  /** Processes a flat scion.review.v1 MessageEvent forwarded from a shared port. */
  handleSharedMessage(e: MessageEvent): void {
    if (!this.port || this.ownsPort) return;
    this.handleMessage(e);
  }

  setTheme(choice: HTMLReviewThemeChoice): void {
    this.themeChoice = choice;
    const resolved = choice === 'system' ? resolveHostColorScheme() : choice;
    this.post({ type: 'setTheme', theme: resolved, tokens: resolveHostThemeTokens(resolved) });
  }

  enable(): void {
    this.post({ type: 'enable' });
  }

  disable(): void {
    this.post({ type: 'disable' });
  }

  arm(): void {
    this.post({ type: 'arm' });
  }

  cancel(): void {
    this.post({ type: 'cancel' });
  }

  locate(target: string | HTMLLocateRequest, scrollIntoView = false): void {
    if (typeof target === 'string') {
      this.post({ type: 'locate', tag: target, scrollIntoView });
      return;
    }
    this.post({
      type: 'locate',
      tag: target.tag ?? '',
      elementPath: target.elementPath ?? [],
      startOffset: target.startOffset,
      endOffset: target.endOffset,
      scrollIntoView: Boolean(target.scrollIntoView),
    });
  }

  requestBlockText(tag: string): void {
    if (!tag) return;
    this.post({ type: 'requestBlockText', tag });
  }

  requestVisibleLayout(): void {
    this.post({ type: 'requestVisibleLayout' });
  }

  /** Unconditionally tears down the bridge, listeners, and observers. */
  destroy(): void {
    this.post({ type: 'disable' });
    this.detachPort();
    this.stopObservingHostTheme();
  }

  private post(payload: Record<string, unknown>): void {
    if (!this.port) return;
    try {
      this.port.postMessage({
        ...payload,
        protocol: HTML_REVIEW_PROTOCOL,
        mountId: this.mountId,
        generation: this.generation,
      });
    } catch {
      // ignore closed port
    }
  }

  private detachPort(): void {
    if (this.port) {
      if (this.ownsPort) {
        this.port.onmessage = null;
        try {
          this.port.close();
        } catch {
          // ignore
        }
      }
      this.port = null;
    }
    this.ownsPort = true;
    this.mountId = '';
  }

  private observeHostTheme(): void {
    this.stopObservingHostTheme();
    const pushSystemTheme = (): void => {
      if (this.themeChoice === 'system') {
        const resolved = resolveHostColorScheme();
        this.post({ type: 'setTheme', theme: resolved, tokens: resolveHostThemeTokens(resolved) });
      }
    };
    if (typeof MutationObserver !== 'undefined' && typeof document !== 'undefined') {
      this.themeObserver = new MutationObserver(pushSystemTheme);
      this.themeObserver.observe(document.documentElement, {
        attributes: true,
        attributeFilter: ['data-theme', 'class'],
      });
    }
    if (typeof window !== 'undefined' && typeof window.matchMedia === 'function') {
      this.colorSchemeMql = window.matchMedia('(prefers-color-scheme: dark)');
      this.onMqlChange = pushSystemTheme;
      this.colorSchemeMql.addEventListener?.('change', this.onMqlChange);
    }
  }

  private stopObservingHostTheme(): void {
    if (this.themeObserver) {
      this.themeObserver.disconnect();
      this.themeObserver = null;
    }
    if (this.colorSchemeMql && this.onMqlChange) {
      this.colorSchemeMql.removeEventListener?.('change', this.onMqlChange);
    }
    this.colorSchemeMql = null;
    this.onMqlChange = null;
  }

  private allowRate(): boolean {
    const now = Date.now();
    if (now - this.msgWindowStart >= 1000) {
      this.msgWindowStart = now;
      this.msgCount = 0;
    }
    this.msgCount += 1;
    return this.msgCount <= MAX_MESSAGES_PER_SEC;
  }

  private handleMessage(e: MessageEvent): void {
    if (!this.allowRate()) return;
    // SEC-2: Reject unexpected transferred ports on MessagePort messages.
    if (e.ports && e.ports.length > 0) return;
    const msg: unknown = e.data;
    if (!isPlainObject(msg)) return;
    const msgType = typeof msg.type === 'string' ? msg.type : '';
    const allowed = ALLOWED_FIELDS.get(msgType);
    if (!allowed) return;
    for (const key of Object.keys(msg)) {
      if (FORBIDDEN_KEYS.has(key) || !allowed.has(key)) return;
    }
    const maxBytes =
      msgType === 'visibleLayout' ? MAX_VISIBLE_LAYOUT_MESSAGE_BYTES : MAX_MESSAGE_BYTES;
    const budget = { remaining: maxBytes };
    if (!measureAllowedPayload(msg, 0, new Set<object>(), budget)) {
      const matchesMount =
        msg.protocol === HTML_REVIEW_PROTOCOL &&
        msg.mountId === this.mountId &&
        msg.generation === this.generation;
      if (matchesMount) {
        if (budget.remaining < 0) {
          console.warn(
            `[HTMLReviewBridge] Dropped ${msgType} message exceeding ${maxBytes}-byte payload budget`
          );
        }
        if (msgType === 'visibleLayout') {
          this.callbacks.onVisibleLayoutRejected?.(budget.remaining < 0 ? 'budget' : 'invalid');
        }
      }
      return;
    }
    if (
      msg.protocol !== HTML_REVIEW_PROTOCOL ||
      msg.mountId !== this.mountId ||
      msg.generation !== this.generation
    ) {
      return;
    }

    switch (msg.type) {
      case 'ready': {
        const file = typeof msg.file === 'string' ? msg.file : '';
        if (file && hasControlOrFormat(file)) return;
        if (this.allowedFiles.size > 0 && file && !this.allowedFiles.has(file)) return;
        const caps: string[] = [];
        if (Array.isArray(msg.capabilities)) {
          if (msg.capabilities.length > MAX_CAPABILITIES) return;
          for (const c of msg.capabilities) {
            if (typeof c !== 'string' || hasControlOrFormat(c) || !CAPABILITY_TOKEN_RE.test(c)) {
              return;
            }
            caps.push(c);
          }
        }
        this.callbacks.onReady?.(file, caps);
        break;
      }
      case 'selection': {
        if (msg.selectionKind !== 'element') return;
        const file = typeof msg.file === 'string' ? msg.file : '';
        const tag = typeof msg.tag === 'string' ? msg.tag : '';
        const excerpt = typeof msg.excerpt === 'string' ? cleanFrameDisplayText(msg.excerpt) : '';
        if (!file) return;
        if (hasControlOrFormat(file) || (tag && hasControlOrFormat(tag))) return;
        if (this.allowedFiles.size > 0 && !this.allowedFiles.has(file)) return;
        const elementPath =
          msg.elementPath !== undefined ? sanitizeElementPath(msg.elementPath) : undefined;
        if (msg.elementPath !== undefined && elementPath === undefined) return;
        const point = msg.point !== undefined ? sanitizePoint(msg.point) : undefined;
        const nearestTag =
          typeof msg.nearestTag === 'string' && !hasControlOrFormat(msg.nearestTag)
            ? msg.nearestTag
            : undefined;
        const nearestTagExcerpt =
          typeof msg.nearestTagExcerpt === 'string'
            ? cleanFrameDisplayText(msg.nearestTagExcerpt)
            : undefined;
        const ev: HTMLSelectionEvent = {
          selectionKind: 'element',
          file,
          tag,
          excerpt,
          rects: sanitizeRects(msg.rects),
        };
        if (elementPath !== undefined) ev.elementPath = elementPath;
        if (point !== undefined) ev.point = point;
        if (nearestTag !== undefined) ev.nearestTag = nearestTag;
        if (nearestTagExcerpt !== undefined) ev.nearestTagExcerpt = nearestTagExcerpt;
        this.callbacks.onSelection?.(ev);
        break;
      }
      case 'textSelection': {
        if (msg.cleared === true) {
          this.callbacks.onTextSelection?.({ cleared: true, rects: [] });
          return;
        }
        const file = typeof msg.file === 'string' ? msg.file : '';
        if (!file || hasControlOrFormat(file)) return;
        if (this.allowedFiles.size > 0 && !this.allowedFiles.has(file)) return;
        const rects = sanitizeRects(msg.rects);
        const anchorRect = sanitizeRect(msg.anchorRect) ?? rects[rects.length - 1];
        if (msg.tooLong === true) {
          this.callbacks.onTextSelection?.({
            tooLong: true,
            scalarLength: typeof msg.scalarLength === 'number' ? msg.scalarLength : undefined,
            file,
            rects,
            anchorRect,
          });
          return;
        }
        const elementPath =
          msg.elementPath !== undefined ? sanitizeElementPath(msg.elementPath) : undefined;
        if (msg.elementPath !== undefined && elementPath === undefined) return;
        const nearestTag =
          typeof msg.nearestTag === 'string' && !hasControlOrFormat(msg.nearestTag)
            ? msg.nearestTag
            : undefined;
        if (msg.multiBlock === true) {
          const excerpt = typeof msg.excerpt === 'string' ? cleanFrameDisplayText(msg.excerpt) : '';
          this.callbacks.onTextSelection?.({
            multiBlock: true,
            file,
            elementPath,
            nearestTag,
            excerpt,
            rects,
            anchorRect,
          });
          return;
        }
        // SEC-7: Preserve exact quote/prefix/suffix and half-open scalar offsets verbatim.
        const quote = typeof msg.quote === 'string' ? msg.quote : '';
        const prefix = typeof msg.prefix === 'string' ? msg.prefix : '';
        const suffix = typeof msg.suffix === 'string' ? msg.suffix : '';
        const startOffset = typeof msg.startOffset === 'number' ? msg.startOffset : -1;
        const endOffset = typeof msg.endOffset === 'number' ? msg.endOffset : -1;
        if (
          !quote ||
          quote.includes('\0') ||
          prefix.includes('\0') ||
          suffix.includes('\0') ||
          !Number.isInteger(startOffset) ||
          !Number.isInteger(endOffset) ||
          startOffset < 0 ||
          endOffset <= startOffset
        ) {
          return;
        }
        const quoteScalars = Array.from(quote).length;
        if (
          quoteScalars > MAX_QUOTE_SCALARS ||
          endOffset - startOffset !== quoteScalars ||
          Array.from(prefix).length > MAX_CONTEXT_SCALARS ||
          Array.from(suffix).length > MAX_CONTEXT_SCALARS
        ) {
          return;
        }
        this.callbacks.onTextSelection?.({
          file,
          elementPath,
          quote,
          prefix,
          suffix,
          startOffset,
          endOffset,
          nearestTag,
          rects,
          anchorRect,
        });
        break;
      }
      case 'geometry': {
        const tag = typeof msg.tag === 'string' ? msg.tag : '';
        const file = typeof msg.file === 'string' ? msg.file : undefined;
        if ((tag && hasControlOrFormat(tag)) || (file && hasControlOrFormat(file))) return;
        if (file && this.allowedFiles.size > 0 && !this.allowedFiles.has(file)) return;
        const verifiedText =
          typeof msg.verifiedText === 'string' && !msg.verifiedText.includes('\0')
            ? msg.verifiedText
            : undefined;
        const style =
          msg.highlightStyle === 'durable' ||
          msg.highlightStyle === 'local' ||
          msg.highlightStyle === 'untagged'
            ? msg.highlightStyle
            : undefined;
        this.callbacks.onGeometry?.({
          tag,
          file,
          rects: sanitizeRects(msg.rects),
          missing: msg.missing === true,
          ambiguous: msg.ambiguous === true,
          verifiedText,
          highlightStyle: style,
        });
        break;
      }
      case 'blockText': {
        const tag = typeof msg.tag === 'string' ? msg.tag : '';
        const file = typeof msg.file === 'string' ? msg.file : undefined;
        if (!tag || hasControlOrFormat(tag) || (file && hasControlOrFormat(file))) return;
        if (file && this.allowedFiles.size > 0 && !this.allowedFiles.has(file)) return;
        const text = typeof msg.text === 'string' && !msg.text.includes('\0') ? msg.text : '';
        this.callbacks.onBlockText?.({
          tag,
          file,
          text,
          rects: sanitizeRects(msg.rects),
          missing: msg.missing === true,
          ambiguous: msg.ambiguous === true,
        });
        break;
      }
      case 'visibleLayout': {
        const parsed = this.parseVisibleLayout(msg);
        if (!parsed) {
          this.callbacks.onVisibleLayoutRejected?.('invalid');
          return;
        }
        this.callbacks.onVisibleLayout?.(parsed);
        break;
      }
      case 'cancelled':
        this.callbacks.onCancelled?.();
        break;
      default:
        // Reject unknown types silently.
        break;
    }
  }

  private parseVisibleLayout(msg: Record<string, unknown>): HTMLVisibleLayoutEvent | null {
    const file = typeof msg.file === 'string' ? msg.file : '';
    if (!file || hasControlOrFormat(file)) return null;
    if (this.allowedFiles.size > 0 && !this.allowedFiles.has(file)) return null;
    const rawTags = msg.tags === undefined ? [] : msg.tags;
    const rawBlocks = msg.blocks === undefined ? [] : msg.blocks;
    const rawAmbiguous = msg.ambiguousTags === undefined ? [] : msg.ambiguousTags;
    if (!Array.isArray(rawTags) || !Array.isArray(rawBlocks) || !Array.isArray(rawAmbiguous)) {
      return null;
    }
    if (
      rawTags.length > MAX_LAYOUT_TAGS ||
      rawBlocks.length > MAX_LAYOUT_BLOCKS ||
      rawAmbiguous.length > MAX_LAYOUT_AMBIGUOUS
    ) {
      return null;
    }

    let totalRects = 0;
    let totalTextChars = 0;
    const tags: HTMLVisibleLayoutTag[] = [];
    for (const item of rawTags) {
      if (!isPlainObject(item) || !hasOnlyAllowedKeys(item, LAYOUT_TAG_FIELDS)) return null;
      if (!isValidReviewTag(item.tag)) return null;
      const rect = sanitizeRect(item.rect);
      if (!rect) return null;
      totalRects += 1;
      if (totalRects > MAX_RECTS) return null;
      const elementPath =
        item.elementPath !== undefined ? sanitizeElementPath(item.elementPath) : undefined;
      if (item.elementPath !== undefined && elementPath === undefined) return null;
      const entry: HTMLVisibleLayoutTag = { tag: item.tag, rect };
      if (elementPath !== undefined) entry.elementPath = elementPath;
      tags.push(entry);
    }

    const blocks: HTMLVisibleLayoutBlock[] = [];
    for (const item of rawBlocks) {
      if (!isPlainObject(item) || !hasOnlyAllowedKeys(item, LAYOUT_BLOCK_FIELDS)) return null;
      const elementPath = sanitizeElementPath(item.elementPath);
      if (!elementPath || elementPath.length === 0) return null;
      const rect = sanitizeRect(item.rect);
      if (!rect) return null;
      totalRects += 1;
      if (totalRects > MAX_RECTS) return null;
      let tag: string | undefined;
      if (item.tag !== undefined) {
        if (!isValidReviewTag(item.tag)) return null;
        tag = item.tag;
      }
      let nearestTag: string | undefined;
      if (item.nearestTag !== undefined) {
        if (!isValidReviewTag(item.nearestTag)) return null;
        nearestTag = item.nearestTag;
      }
      let text: string | undefined;
      if (item.text !== undefined) {
        if (typeof item.text !== 'string' || item.text.includes('\0')) return null;
        totalTextChars += item.text.length;
        if (totalTextChars > MAX_LAYOUT_TEXT_CHARS) return null;
        text = item.text;
      }
      let lines: HTMLVisibleLayoutLine[] | undefined;
      if (item.lines !== undefined) {
        if (!Array.isArray(item.lines)) return null;
        lines = [];
        for (const rawLine of item.lines) {
          if (!isPlainObject(rawLine) || !hasOnlyAllowedKeys(rawLine, LAYOUT_LINE_FIELDS)) {
            return null;
          }
          const start = rawLine.start;
          const end = rawLine.end;
          if (
            typeof start !== 'number' ||
            typeof end !== 'number' ||
            !Number.isInteger(start) ||
            !Number.isInteger(end) ||
            start < 0 ||
            end <= start
          ) {
            return null;
          }
          const lr = sanitizeRect(rawLine);
          if (!lr) return null;
          totalRects += 1;
          if (totalRects > MAX_RECTS) return null;
          lines.push({ start, end, ...lr });
        }
      }
      const block: HTMLVisibleLayoutBlock = { elementPath, rect };
      if (tag !== undefined) block.tag = tag;
      if (nearestTag !== undefined) block.nearestTag = nearestTag;
      if (text !== undefined) block.text = text;
      if (lines !== undefined && lines.length > 0) block.lines = lines;
      blocks.push(block);
    }

    const ambiguousTags: string[] = [];
    for (const a of rawAmbiguous) {
      if (!isValidReviewTag(a)) return null;
      ambiguousTags.push(a);
    }

    return { file, tags, blocks, ambiguousTags };
  }
}
