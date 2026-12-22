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
 * Parent-side scion.app.v1 negotiated MessageChannel bridge for opted-in
 * interactive HTML artifact apps (ptone/scion#12159, design §Viewer and message contract).
 *
 * - Negotiates one MessageChannel port per document via `scion.app.v1:bootstrap`.
 * - Transfers the port ONLY to `iframe.contentWindow`.
 * - Accepts ONLY port messages after bootstrap.
 * - Enforces exact keys (`protocol`, `mountId`, `generation`, `type`, `correlationId`,
 *   `payload`), strict direction, generation/mount matching, 32 KiB cap, rate limit,
 *   and 5-second `ready` acknowledgement timeout.
 * - Multiplexes unchanged flat `scion.review.v1` messages to an attached review
 *   bridge ONLY when review is enabled, without adding `channel` or `correlationId`
 *   to `scion.review.v1` envelopes.
 */

import {
  HTML_REVIEW_PROTOCOL,
  resolveHostColorScheme,
  resolveHostThemeTokens,
  type HTMLReviewThemeChoice,
} from '../artifact-review/html-review-bridge.js';
import type { HTMLReviewBridgeLike } from '../artifact-review/html-review-loader.js';

export const APP_BRIDGE_PROTOCOL = 'scion.app.v1';
export const APP_BOOTSTRAP_TYPE = `${APP_BRIDGE_PROTOCOL}:bootstrap`;
export const APP_READY_TIMEOUT_MS = 5000;
export const MAX_APP_MESSAGE_BYTES = 32 * 1024;
const MAX_APP_MESSAGES_PER_SEC = 30;
const MAX_CORRELATION_ID_LEN = 128;
const ACTION_ID_RE = /^[A-Za-z][A-Za-z0-9_]{0,63}$/;
const CONTROL_OR_FORMAT_RE = /[\p{Cc}\p{Cf}]/u;
const FORBIDDEN_KEYS = new Set(['__proto__', 'constructor', 'prototype']);

export type AppOfferedChannel = 'app' | 'review';

const ALLOWED_CHANNELS = new Set<string>(['app', 'review']);
const ENVELOPE_KEYS = new Set([
  'protocol',
  'mountId',
  'generation',
  'type',
  'correlationId',
  'payload',
]);
const FRAME_TO_SHELL_TYPES = new Set(['ready', 'propose']);
const READY_PAYLOAD_KEYS = new Set(['channels', 'file']);
const PROPOSE_PAYLOAD_KEYS = new Set(['action', 'input']);

export interface AppReadyEvent {
  mountId: string;
  generation: number;
  file: string;
  channels: AppOfferedChannel[];
  appSupported: boolean;
  reviewSupported: boolean;
}

export interface AppProposalEvent {
  mountId: string;
  generation: number;
  correlationId: string;
  action: string;
  input: Record<string, unknown>;
}

export interface AppBridgeCallbacks {
  onReady?: (ev: AppReadyEvent) => void;
  onReadyTimeout?: (mountId: string, generation: number) => void;
  onPropose?: (ev: AppProposalEvent) => void;
  onInvalidated?: (reason: string) => void;
}

export interface AppBridgeAttachOptions {
  themeChoice?: HTMLReviewThemeChoice | undefined;
  offeredChannels?: AppOfferedChannel[] | undefined;
  readyTimeoutMs?: number | undefined;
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

function isPlainObject(v: unknown): v is Record<string, unknown> {
  if (typeof v !== 'object' || v === null || Array.isArray(v)) return false;
  const proto: unknown = Object.getPrototypeOf(v);
  return proto === Object.prototype || proto === null;
}

function hasExactKeys(obj: Record<string, unknown>, required: ReadonlySet<string>): boolean {
  const keys = Object.keys(obj);
  if (keys.length !== required.size) return false;
  for (const k of keys) {
    if (FORBIDDEN_KEYS.has(k) || !required.has(k)) return false;
  }
  return true;
}

function hasOnlyAllowedKeys(obj: Record<string, unknown>, allowed: ReadonlySet<string>): boolean {
  for (const k of Object.keys(obj)) {
    if (FORBIDDEN_KEYS.has(k) || !allowed.has(k)) return false;
  }
  return true;
}

function hasControlOrFormat(value: string): boolean {
  return CONTROL_OR_FORMAT_RE.test(value);
}

/**
 * Cycle-safe, bounded-depth byte budget check without JSON.stringify on raw
 * untrusted structured-clone data. Rejects envelopes > MAX_APP_MESSAGE_BYTES.
 */
function measurePayloadBudget(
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
    if (!Number.isFinite(val)) return false;
    budget.remaining -= 16;
    return budget.remaining >= 0;
  }
  if (typeof val === 'string') {
    budget.remaining -= val.length * 2 + 4;
    return budget.remaining >= 0;
  }
  if (Array.isArray(val)) {
    if (seen.has(val) || val.length > 64) return false;
    seen.add(val);
    budget.remaining -= 8;
    for (let i = 0; i < val.length; i++) {
      if (!(i in val)) {
        seen.delete(val);
        return false;
      }
      if (!measurePayloadBudget(val[i], depth + 1, seen, budget)) {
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
    if (keys.length > 32) {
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
      if (!measurePayloadBudget(val[k], depth + 1, seen, budget)) {
        seen.delete(val);
        return false;
      }
    }
    seen.delete(val);
    return true;
  }
  return false;
}

export class ArtifactAppBridge {
  private port: MessagePort | null = null;
  private mountId = '';
  private generation = 0;
  private offeredChannels = new Set<AppOfferedChannel>();
  private negotiatedChannels = new Set<AppOfferedChannel>();
  private ready = false;
  private readyTimedOut = false;
  private readyTimer: ReturnType<typeof setTimeout> | null = null;
  private allowedFiles = new Set<string>();
  private callbacks: AppBridgeCallbacks;
  private reviewBridge: HTMLReviewBridgeLike | null = null;
  private reviewEnabled = false;
  private msgWindowStart = 0;
  private msgCount = 0;
  private themeChoice: HTMLReviewThemeChoice = 'system';
  private themeObserver: MutationObserver | null = null;
  private colorSchemeMql: MediaQueryList | null = null;
  private onMqlChange: (() => void) | null = null;

  constructor(callbacks: AppBridgeCallbacks) {
    this.callbacks = callbacks;
  }

  get currentMountId(): string {
    return this.mountId;
  }

  get currentGeneration(): number {
    return this.generation;
  }

  get isReady(): boolean {
    return this.ready;
  }

  get isReadyTimedOut(): boolean {
    return this.readyTimedOut;
  }

  get isAppChannelActive(): boolean {
    return this.ready && !this.readyTimedOut && this.negotiatedChannels.has('app');
  }

  setAllowedFiles(files: Iterable<string>): void {
    this.allowedFiles = new Set(files);
  }

  /**
   * Attaches or detaches the review parser on the negotiated port.
   * When reviewEnabled is false, flat scion.review.v1 messages are ignored
   * while scion.app.v1 stays active.
   */
  setReviewBridge(bridge: HTMLReviewBridgeLike | null, enabled: boolean): void {
    this.reviewBridge = bridge;
    this.reviewEnabled = Boolean(bridge && enabled);
    if (bridge && enabled && this.port && this.mountId) {
      bridge.attachSharedPort?.(this.port, this.mountId, this.generation, this.themeChoice);
    }
  }

  /**
   * Establishes a fresh MessageChannel to `iframe.contentWindow` using
   * `scion.app.v1:bootstrap` and starts the 5-second ready timer.
   */
  attach(iframe: HTMLIFrameElement, opts: AppBridgeAttachOptions = {}): string | null {
    this.invalidate('reattach');
    const win = iframe.contentWindow;
    if (!win || typeof MessageChannel === 'undefined') {
      return null;
    }

    const themeChoice = opts.themeChoice ?? 'system';
    const channels: AppOfferedChannel[] =
      opts.offeredChannels && opts.offeredChannels.length > 0
        ? Array.from(new Set(opts.offeredChannels))
        : ['app'];
    const timeoutMs = opts.readyTimeoutMs ?? APP_READY_TIMEOUT_MS;

    this.themeChoice = themeChoice;
    this.mountId = randomMountId();
    this.generation += 1;
    this.offeredChannels = new Set(channels);
    this.negotiatedChannels.clear();
    this.ready = false;
    this.readyTimedOut = false;

    const channel = new MessageChannel();
    this.port = channel.port1;
    const expectedMount = this.mountId;
    const expectedGen = this.generation;
    this.port.onmessage = (e: MessageEvent): void => {
      if (this.mountId !== expectedMount || this.generation !== expectedGen) return;
      this.handleMessage(e);
    };
    this.port.start();

    if (this.reviewBridge && this.reviewEnabled) {
      this.reviewBridge.attachSharedPort?.(this.port, this.mountId, this.generation, themeChoice);
    }

    const resolvedTheme = themeChoice === 'system' ? resolveHostColorScheme() : themeChoice;
    const tokens = resolveHostThemeTokens(resolvedTheme);

    // Transfer port ONLY to the mounted iframe.contentWindow.
    win.postMessage(
      {
        type: APP_BOOTSTRAP_TYPE,
        mountId: this.mountId,
        generation: this.generation,
        theme: resolvedTheme,
        tokens,
        channels,
      },
      '*',
      [channel.port2]
    );

    this.readyTimer = setTimeout(() => {
      this.readyTimer = null;
      if (this.mountId !== expectedMount || this.generation !== expectedGen || this.ready) return;
      this.readyTimedOut = true;
      this.callbacks.onReadyTimeout?.(expectedMount, expectedGen);
    }, timeoutMs);

    this.observeHostTheme();
    return this.mountId;
  }

  setTheme(choice: HTMLReviewThemeChoice): void {
    this.themeChoice = choice;
    const resolved = choice === 'system' ? resolveHostColorScheme() : choice;
    const tokens = resolveHostThemeTokens(resolved);
    this.postApp('setTheme', 'shell:theme', { theme: resolved, tokens });
    if (this.reviewBridge && this.reviewEnabled) {
      this.reviewBridge.setTheme(choice);
    }
  }

  /** Replies `declined` on the matching correlationId. Never sends secrets or review data. */
  sendDeclined(correlationId: string, reason = 'user_declined'): void {
    this.postApp('declined', correlationId, { reason });
  }

  /** Replies `accepted` on the matching correlationId (no binding, requestId, or credentials). */
  sendAccepted(correlationId: string): void {
    this.postApp('accepted', correlationId, {});
  }

  /** Replies `failed` with a safe stable reason code only (never raw agent errors). */
  sendFailed(correlationId: string, reason: string): void {
    this.postApp('failed', correlationId, { reason });
  }

  /**
   * Replies `completed` on the matching correlationId.
   * Phase 1 renders the answer as plain text in trusted chrome only and does
   * NOT return answer content to frame JavaScript.
   */
  sendCompleted(correlationId: string): void {
    this.postApp('completed', correlationId, {});
  }

  /**
   * Pushes a Hub-managed, schema-validated state snapshot to the frame over
   * the negotiated MessagePort (ptone/scion#12473).
   */
  sendState(revision: number, state: Record<string, string | number | boolean>): void {
    this.postApp('state', 'shell:state', { revision, state });
  }

  /**
   * Closes the active port, clears timers, and invalidates pending UI on
   * frame load, version change, capability expiry, unmount, identity change,
   * or permissions loss.
   */
  invalidate(reason: string): void {
    const hadPort = this.port !== null || this.mountId !== '';
    this.clearReadyTimer();
    this.detachPort();
    this.stopObservingHostTheme();
    this.ready = false;
    this.readyTimedOut = false;
    this.offeredChannels.clear();
    this.negotiatedChannels.clear();
    if (hadPort) {
      this.callbacks.onInvalidated?.(reason);
    }
  }

  destroy(): void {
    this.reviewBridge = null;
    this.reviewEnabled = false;
    this.invalidate('destroy');
  }

  private postApp(type: string, correlationId: string, payload: Record<string, unknown>): void {
    if (!this.port || !this.mountId) return;
    try {
      this.port.postMessage({
        protocol: APP_BRIDGE_PROTOCOL,
        mountId: this.mountId,
        generation: this.generation,
        type,
        correlationId,
        payload,
      });
    } catch {
      // ignore closed port
    }
  }

  private clearReadyTimer(): void {
    if (this.readyTimer !== null) {
      clearTimeout(this.readyTimer);
      this.readyTimer = null;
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
    const pushSystemTheme = (): void => {
      if (this.themeChoice === 'system') {
        const resolved = resolveHostColorScheme();
        const tokens = resolveHostThemeTokens(resolved);
        this.postApp('setTheme', 'shell:theme', { theme: resolved, tokens });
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
    return this.msgCount <= MAX_APP_MESSAGES_PER_SEC;
  }

  private handleMessage(e: MessageEvent): void {
    if (!this.allowRate()) return;
    // Reject unexpected transferred ports on port messages.
    if (e.ports && e.ports.length > 0) return;

    const msg: unknown = e.data;
    if (!isPlainObject(msg)) return;

    // Multiplex flat scion.review.v1 messages ONLY when review is enabled.
    if (msg.protocol === HTML_REVIEW_PROTOCOL) {
      if (this.reviewEnabled && this.reviewBridge) {
        this.reviewBridge.handleSharedMessage?.(e);
      }
      return;
    }

    // Strict scion.app.v1 envelope check: exact 6 keys, no extras, no missing keys.
    if (!hasExactKeys(msg, ENVELOPE_KEYS)) return;
    if (
      msg.protocol !== APP_BRIDGE_PROTOCOL ||
      msg.mountId !== this.mountId ||
      msg.generation !== this.generation
    ) {
      return;
    }

    if (typeof msg.type !== 'string' || !FRAME_TO_SHELL_TYPES.has(msg.type)) {
      return;
    }

    if (
      typeof msg.correlationId !== 'string' ||
      msg.correlationId.length === 0 ||
      msg.correlationId.length > MAX_CORRELATION_ID_LEN ||
      hasControlOrFormat(msg.correlationId)
    ) {
      return;
    }

    if (!isPlainObject(msg.payload)) {
      return;
    }

    if (!measurePayloadBudget(msg, 0, new Set<object>(), { remaining: MAX_APP_MESSAGE_BYTES })) {
      return;
    }

    if (msg.type === 'ready') {
      this.handleReady(msg.payload);
      return;
    }

    if (msg.type === 'propose') {
      this.handlePropose(msg.correlationId, msg.payload);
    }
  }

  private handleReady(payload: Record<string, unknown>): void {
    if (this.ready || this.readyTimedOut) return;
    if (!hasOnlyAllowedKeys(payload, READY_PAYLOAD_KEYS)) return;
    if (!Array.isArray(payload.channels)) return;

    const acceptedChannels: AppOfferedChannel[] = [];
    for (const ch of payload.channels) {
      if (typeof ch !== 'string' || !ALLOWED_CHANNELS.has(ch)) {
        return;
      }
      const typed = ch as AppOfferedChannel;
      if (!this.offeredChannels.has(typed)) {
        // Reject unknown or unoffered capability.
        return;
      }
      if (!acceptedChannels.includes(typed)) {
        acceptedChannels.push(typed);
      }
    }

    const file = payload.file === undefined ? '' : payload.file;
    if (typeof file !== 'string' || hasControlOrFormat(file)) return;
    if (file && this.allowedFiles.size > 0 && !this.allowedFiles.has(file)) return;

    this.clearReadyTimer();
    this.ready = true;
    this.negotiatedChannels = new Set(acceptedChannels);

    this.callbacks.onReady?.({
      mountId: this.mountId,
      generation: this.generation,
      file,
      channels: acceptedChannels,
      appSupported: this.negotiatedChannels.has('app'),
      reviewSupported: this.negotiatedChannels.has('review'),
    });
  }

  private handlePropose(correlationId: string, payload: Record<string, unknown>): void {
    if (!this.isAppChannelActive) return;
    if (!hasExactKeys(payload, PROPOSE_PAYLOAD_KEYS)) return;
    if (typeof payload.action !== 'string' || !ACTION_ID_RE.test(payload.action)) return;
    if (!isPlainObject(payload.input)) return;

    this.callbacks.onPropose?.({
      mountId: this.mountId,
      generation: this.generation,
      correlationId,
      action: payload.action,
      input: payload.input,
    });
  }
}
