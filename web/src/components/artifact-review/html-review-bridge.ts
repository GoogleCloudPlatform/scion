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
const MAX_RECTS = 100;
const MAX_MESSAGES_PER_SEC = 30;

export type HTMLReviewThemeChoice = 'system' | 'light' | 'dark';

export interface HTMLHighlightRect {
  x: number;
  y: number;
  width: number;
  height: number;
}

export interface HTMLSelectionEvent {
  selectionKind: 'element';
  file: string;
  tag: string;
  excerpt: string;
  rects: HTMLHighlightRect[];
}

export interface HTMLGeometryEvent {
  tag: string;
  file?: string | undefined;
  rects: HTMLHighlightRect[];
  missing?: boolean | undefined;
}

export interface HTMLReviewBridgeCallbacks {
  onReady?: (file: string, capabilities: string[]) => void;
  onSelection?: (sel: HTMLSelectionEvent) => void;
  onGeometry?: (geom: HTMLGeometryEvent) => void;
  onCancelled?: () => void;
}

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

function sanitizeRects(raw: unknown): HTMLHighlightRect[] {
  if (!Array.isArray(raw)) return [];
  const out: HTMLHighlightRect[] = [];
  const limit = Math.min(raw.length, MAX_RECTS);
  for (let i = 0; i < limit; i++) {
    const r = raw[i] as Record<string, unknown> | null;
    if (!r || typeof r !== 'object') continue;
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
      continue;
    }
    out.push({ x, y, width, height });
  }
  return out;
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
    ]),
  ],
  [
    'geometry',
    new Set(['protocol', 'mountId', 'generation', 'type', 'tag', 'file', 'rects', 'missing']),
  ],
  ['cancelled', new Set(['protocol', 'mountId', 'generation', 'type'])],
]);

function isPlainObject(v: unknown): v is Record<string, unknown> {
  if (typeof v !== 'object' || v === null) return false;
  const proto: unknown = Object.getPrototypeOf(v);
  return proto === Object.prototype || proto === null;
}

/**
 * SEC-2: Bounded-depth, cycle-safe byte-budget measure without JSON.stringify
 * on raw untrusted structured-clone payloads. Rejects non-plain objects,
 * prototype keys, cycles, and payloads exceeding MAX_MESSAGE_BYTES.
 */
function measureAllowedPayload(
  val: unknown,
  depth: number,
  seen: Set<object>,
  budget: { remaining: number }
): boolean {
  if (depth > 4 || budget.remaining < 0) return false;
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
      if (!(i in val)) return false;
      if (!measureAllowedPayload(val[i], depth + 1, seen, budget)) return false;
    }
    return true;
  }
  if (isPlainObject(val)) {
    if (seen.has(val)) return false;
    seen.add(val);
    const keys = Object.keys(val);
    if (keys.length > 16) return false;
    for (const k of keys) {
      if (FORBIDDEN_KEYS.has(k)) return false;
      budget.remaining -= k.length * 2 + 8;
      if (budget.remaining < 0) return false;
      if (!measureAllowedPayload(val[k], depth + 1, seen, budget)) return false;
    }
    return true;
  }
  return false;
}

export class HTMLReviewBridge {
  private port: MessagePort | null = null;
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
    this.port = channel.port1;
    this.port.onmessage = (e: MessageEvent): void => this.handleMessage(e);
    this.port.start();

    const resolvedTheme = themeChoice === 'system' ? resolveHostColorScheme() : themeChoice;

    // Opaque sandboxed iframe has origin "null", requiring wildcard targetOrigin
    // for bootstrap only; all subsequent messages travel over the private MessagePort.
    win.postMessage(
      {
        type: `${HTML_REVIEW_PROTOCOL}:bootstrap`,
        mountId: this.mountId,
        generation: this.generation,
        theme: resolvedTheme,
      },
      '*',
      [channel.port2]
    );
    this.observeHostTheme();
    return true;
  }

  setTheme(choice: HTMLReviewThemeChoice): void {
    this.themeChoice = choice;
    const resolved = choice === 'system' ? resolveHostColorScheme() : choice;
    this.post({ type: 'setTheme', theme: resolved });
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

  locate(tag: string, scrollIntoView = false): void {
    this.post({ type: 'locate', tag, scrollIntoView });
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
      this.port.onmessage = null;
      try {
        this.port.close();
      } catch {
        // ignore
      }
      this.port = null;
    }
    this.mountId = '';
  }

  private observeHostTheme(): void {
    this.stopObservingHostTheme();
    if (typeof MutationObserver !== 'undefined' && typeof document !== 'undefined') {
      this.themeObserver = new MutationObserver(() => {
        if (this.themeChoice === 'system') {
          this.post({ type: 'setTheme', theme: resolveHostColorScheme() });
        }
      });
      this.themeObserver.observe(document.documentElement, {
        attributes: true,
        attributeFilter: ['data-theme', 'class'],
      });
    }
    if (typeof window !== 'undefined' && typeof window.matchMedia === 'function') {
      this.colorSchemeMql = window.matchMedia('(prefers-color-scheme: dark)');
      this.onMqlChange = (): void => {
        if (this.themeChoice === 'system') {
          this.post({ type: 'setTheme', theme: resolveHostColorScheme() });
        }
      };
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
    if (!measureAllowedPayload(msg, 0, new Set<object>(), { remaining: MAX_MESSAGE_BYTES })) {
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
        const caps = Array.isArray(msg.capabilities)
          ? msg.capabilities.filter((c): c is string => typeof c === 'string')
          : [];
        this.callbacks.onReady?.(file, caps);
        break;
      }
      case 'selection': {
        if (msg.selectionKind !== 'element') return;
        const file = typeof msg.file === 'string' ? msg.file : '';
        const tag = typeof msg.tag === 'string' ? msg.tag : '';
        const excerpt = typeof msg.excerpt === 'string' ? cleanFrameDisplayText(msg.excerpt) : '';
        if (!tag || !file) return;
        if (hasControlOrFormat(file) || hasControlOrFormat(tag)) return;
        if (this.allowedFiles.size > 0 && !this.allowedFiles.has(file)) return;
        this.callbacks.onSelection?.({
          selectionKind: 'element',
          file,
          tag,
          excerpt,
          rects: sanitizeRects(msg.rects),
        });
        break;
      }
      case 'geometry': {
        const tag = typeof msg.tag === 'string' ? msg.tag : '';
        const file = typeof msg.file === 'string' ? msg.file : undefined;
        if ((tag && hasControlOrFormat(tag)) || (file && hasControlOrFormat(file))) return;
        if (file && this.allowedFiles.size > 0 && !this.allowedFiles.has(file)) return;
        this.callbacks.onGeometry?.({
          tag,
          file,
          rects: sanitizeRects(msg.rects),
          missing: msg.missing === true,
        });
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
}
