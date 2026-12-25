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
 * Trusted host-side bridge for unidirectional `scion.links.v1` attachment link
 * handoffs from sandboxed HTML artifact iframes (`sandbox="allow-scripts"`,
 * opaque `'null'` origin).
 *
 * Invariants:
 * - Strictly one-way (frame -> host): never replies, acknowledges, or leaks
 *   status back to the iframe.
 * - Fails closed on missing/mismatched source, non-'null' origin, non-plain
 *   or extra-key payloads, malformed UUIDs, missing/inactive user activation,
 *   already-open preview, post-close cooldown, or rate-limit bursts.
 */

export const HTML_LINK_PROTOCOL = 'scion.links.v1';
export const HTML_LINK_POST_CLOSE_COOLDOWN_MS = 500;
export const HTML_LINK_RATE_LIMIT_MAX = 5;
export const HTML_LINK_RATE_LIMIT_WINDOW_MS = 10_000;

const CANONICAL_UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

export interface OpenAttachmentMessage {
  protocol: 'scion.links.v1';
  type: 'open-attachment';
  attachmentId: string;
}

export interface HtmlLinkBridgeOptions {
  /** Returns the currently mounted sandboxed HTML iframe, or null. */
  getIframe: () => HTMLIFrameElement | null;
  /** Called in trusted host chrome with a validated lowercase 36-char UUID. */
  onOpenAttachment: (attachmentId: string) => void;
  /** Returns true when a preview overlay is already open (single-open guard). */
  isPreviewOpen?: () => boolean;
  /**
   * Transient user-activation check. Defaults to fail-closed
   * `Boolean(typeof navigator !== 'undefined' && navigator.userActivation?.isActive)`.
   * Override only in unit tests.
   */
  isUserActive?: () => boolean;
  /** Monotonic/wall clock in ms; defaults to `Date.now`. Override only in unit tests. */
  now?: () => number;
}

function defaultIsUserActive(): boolean {
  return Boolean(typeof navigator !== 'undefined' && navigator.userActivation?.isActive);
}

export class HtmlLinkBridge {
  private attached = false;
  private lastClosedAt: number | null = null;
  private openTimestamps: number[] = [];
  private readonly isUserActive: () => boolean;
  private readonly now: () => number;

  constructor(private readonly opts: HtmlLinkBridgeOptions) {
    this.isUserActive = opts.isUserActive ?? defaultIsUserActive;
    this.now = opts.now ?? (() => Date.now());
  }

  attach(): void {
    if (this.attached || typeof window === 'undefined') return;
    window.addEventListener('message', this.onMessage);
    this.attached = true;
  }

  detach(): void {
    if (!this.attached || typeof window === 'undefined') return;
    window.removeEventListener('message', this.onMessage);
    this.attached = false;
  }

  /** Call when the host preview dialog closes to start the post-close cooldown. */
  notifyPreviewClosed(): void {
    this.lastClosedAt = this.now();
  }

  /** Reset rate-limit and cooldown state (e.g. when switching artifacts/frames). */
  reset(): void {
    this.lastClosedAt = null;
    this.openTimestamps = [];
  }

  private onMessage = (event: MessageEvent): void => {
    const iframe = this.opts.getIframe();
    const expectedSource = iframe?.contentWindow ?? null;
    if (!expectedSource || event.source === null || event.source !== expectedSource) {
      return;
    }
    if (event.origin !== 'null') {
      return;
    }

    const data: unknown = event.data;
    if (!data || typeof data !== 'object' || Array.isArray(data)) {
      return;
    }
    const proto: unknown = Object.getPrototypeOf(data);
    if (proto !== Object.prototype && proto !== null) {
      return;
    }
    const keys = Object.keys(data);
    if (keys.length !== 3) {
      return;
    }
    if (
      !Object.prototype.hasOwnProperty.call(data, 'protocol') ||
      !Object.prototype.hasOwnProperty.call(data, 'type') ||
      !Object.prototype.hasOwnProperty.call(data, 'attachmentId')
    ) {
      return;
    }

    const rec = data as Record<string, unknown>;
    if (rec.protocol !== HTML_LINK_PROTOCOL || rec.type !== 'open-attachment') {
      return;
    }
    if (typeof rec.attachmentId !== 'string' || !CANONICAL_UUID_RE.test(rec.attachmentId)) {
      return;
    }

    if (!this.isUserActive()) {
      return;
    }
    if (this.opts.isPreviewOpen?.()) {
      return;
    }

    const now = this.now();
    if (this.lastClosedAt !== null && now - this.lastClosedAt < HTML_LINK_POST_CLOSE_COOLDOWN_MS) {
      return;
    }

    this.openTimestamps = this.openTimestamps.filter(
      (ts) => now - ts < HTML_LINK_RATE_LIMIT_WINDOW_MS
    );
    if (this.openTimestamps.length >= HTML_LINK_RATE_LIMIT_MAX) {
      return;
    }
    this.openTimestamps.push(now);

    this.opts.onOpenAttachment(rec.attachmentId.toLowerCase());
  };
}
