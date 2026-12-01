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
 * Shared loads of the chat space list and DM list.
 *
 * At startup several owners need these lists at once: the chat page (DM
 * unread dots, DM deep links) and the space rail. Each used to issue its own
 * request, so a cold `/chat` asked the hub for `/chat/spaces` and
 * `/chat/dms` more than once — and those are among the heaviest chat
 * endpoints. Going through this module they share one request.
 *
 * Three ways to ask:
 *
 * - `{ maxAgeMs }` (an initial load): join a request already in flight, or
 *   reuse a result whose request started at most `maxAgeMs` ago.
 * - `{ startedAfter }` (a refresh for a known event): join or reuse a
 *   request that started after the event was delivered — another owner's
 *   refresh for the same event — and otherwise fetch.
 * - no options (a refresh after something may have changed — an SSE event,
 *   a reconnect, a mutation): always start a new request. A request already
 *   in flight may have been answered before the change, so joining it would
 *   be wrong. Later initial loads can then join or reuse this one.
 *
 * Results are parsed JSON bodies (a `Response` body can only be read once).
 * A failed load resolves to `null` and is not cached, so the next caller
 * retries.
 */

import { apiFetch } from './api.js';

/**
 * How old a completed startup load may be and still be reused by another
 * owner's initial load. Long enough to cover the gap between the chat
 * page's and the rail's requests (each issued after its own lazy import);
 * short enough that a real navigation back to chat later fetches again.
 */
export const CHAT_STARTUP_REUSE_MS = 5_000;

export interface SharedLoadOptions {
  /** Accept an in-flight request, or a result whose request started at most this long ago. */
  maxAgeMs?: number;
  /**
   * Accept a request (in flight or done) that started after this instant, on the `performance.now()` clock — e.g. a DOM event's
   * `timeStamp`. A request started after an event was delivered reflects
   * it, so a refresh for that event can share it instead of fetching again.
   */
  startedAfter?: number;
  /**
   * Override single-flight queuing for this call: when true, if a request is
   * already in flight, wait and coalesce into a single trailing follow-up
   * instead of launching a concurrent request.
   */
  singleFlight?: boolean;
}

/** The clock `startedAfter` is measured on, matching `Event.timeStamp`. */
export function chatLoadClock(): number {
  return performance.now();
}

interface Entry<T> {
  startedAt: number;
  promise: Promise<T | null>;
}

export interface SharedJsonLoadConfig {
  /**
   * Keep at most one HTTP request in flight at a time. When a fresher load is
   * requested while a request is already in flight, queue at most one trailing
   * follow-up request instead of launching concurrent requests.
   */
  singleFlight?: boolean;
}

/** Default cooldown when the server returns 429 without a valid Retry-After header. */
const DEFAULT_RATE_LIMIT_COOLDOWN_MS = 2_000;
const MIN_RATE_LIMIT_COOLDOWN_MS = 1_000;
const MAX_RATE_LIMIT_COOLDOWN_MS = 60_000;

/** Parses an HTTP Retry-After header value into milliseconds, clamped to [1s, 60s]. */
export function parseRetryAfterMs(header: string | null, nowMs: number = Date.now()): number {
  if (!header) return DEFAULT_RATE_LIMIT_COOLDOWN_MS;
  const trimmed = header.trim();
  if (/^\d+$/.test(trimmed)) {
    const ms = Number(trimmed) * 1_000;
    return Math.min(MAX_RATE_LIMIT_COOLDOWN_MS, Math.max(MIN_RATE_LIMIT_COOLDOWN_MS, ms));
  }
  const dateMs = Date.parse(trimmed);
  if (Number.isFinite(dateMs)) {
    const ms = dateMs - nowMs;
    return Math.min(MAX_RATE_LIMIT_COOLDOWN_MS, Math.max(MIN_RATE_LIMIT_COOLDOWN_MS, ms));
  }
  return DEFAULT_RATE_LIMIT_COOLDOWN_MS;
}

/**
 * One shared, coalesced GET whose parsed body is reused by several owners.
 */
export class SharedJsonLoad<T> {
  private entry: Entry<T> | null = null;
  private inFlight: Entry<T> | null = null;
  private queued: Promise<T | null> | null = null;
  private cooldownUntil = -Infinity;
  private generation = 0;
  private readonly singleFlight: boolean;

  constructor(
    private readonly fetchOnce: () => Promise<T | null>,
    private readonly now: () => number = chatLoadClock,
    config: SharedJsonLoadConfig = {}
  ) {
    this.singleFlight = config.singleFlight ?? false;
  }

  /**
   * Every caller sharing a load receives the same parsed object: treat it
   * as read-only, and copy before changing anything in it.
   */
  load(options: SharedLoadOptions = {}): Promise<T | null> {
    const { maxAgeMs, startedAfter } = options;
    const current = this.entry;
    if (current && (maxAgeMs !== undefined || startedAfter !== undefined)) {
      // Both options must hold. `startedAfter` is strict: a request started
      // in the same clock tick as the event may have been sent before it.
      const youngEnough = maxAgeMs === undefined || this.now() - current.startedAt <= maxAgeMs;
      const afterEvent = startedAfter === undefined || current.startedAt > startedAfter;
      if (youngEnough && afterEvent) return current.promise;
    }
    if (this.now() < this.cooldownUntil) {
      return Promise.resolve(null);
    }
    const useSingleFlight =
      options.singleFlight ??
      (this.singleFlight && (maxAgeMs !== undefined || startedAfter !== undefined));
    if (useSingleFlight && this.inFlight !== null) {
      if (this.queued !== null) return this.queued;
      const waitingOn = this.inFlight;
      const gen = this.generation;
      const trailing = waitingOn.promise.then(() => {
        if (this.queued === trailing) this.queued = null;
        if (this.generation !== gen) return null;
        if (this.now() < this.cooldownUntil) return null;
        return this.start();
      });
      this.queued = trailing;
      return trailing;
    }
    return this.start();
  }

  /** When the current (latest) request was sent, if there is one. */
  startedAt(): number | undefined {
    return this.entry?.startedAt;
  }

  /** Suppress new network requests for `ms` milliseconds (e.g. after HTTP 429). */
  setCooldown(ms: number): void {
    if (ms <= 0) return;
    this.cooldownUntil = Math.max(this.cooldownUntil, this.now() + ms);
  }

  /** Forget the cached result; the next load of any kind fetches. */
  invalidate(): void {
    this.generation++;
    this.entry = null;
    this.inFlight = null;
    this.queued = null;
    this.cooldownUntil = -Infinity;
  }

  private start(): Promise<T | null> {
    const entry: Entry<T> = { startedAt: this.now(), promise: Promise.resolve(null) };
    entry.promise = this.fetchOnce()
      .catch(() => null)
      .then((value) => {
        if (this.inFlight === entry) this.inFlight = null;
        // A failure is not worth sharing: drop it so the next caller retries,
        // unless a newer request has replaced this one in the meantime.
        if (value === null && this.entry === entry) this.entry = null;
        return value;
      });
    this.entry = entry;
    this.inFlight = entry;
    return entry.promise;
  }
}

/** Fetches `path` and returns its JSON body, or null for a non-OK response or a network error. */
async function fetchJson<T>(
  path: string,
  onRateLimited?: (retryAfterMs: number) => void
): Promise<T | null> {
  try {
    const res = await apiFetch(path);
    if (res.status === 429) {
      onRateLimited?.(parseRetryAfterMs(res.headers?.get('Retry-After') ?? null));
      return null;
    }
    if (!res.ok) return null;
    return (await res.json()) as T;
  } catch {
    return null;
  }
}

/** The body of `GET /api/v1/chat/spaces`, as far as the shared loader is concerned. */
export interface ChatSpacesBody {
  spaces?: unknown[];
}

/** The body of `GET /api/v1/chat/dms`, as far as the shared loader is concerned. */
export interface ChatDMsBody {
  dms?: unknown[];
}

/** The page-wide shared `/api/v1/chat/spaces` load. */
export const chatSpacesLoad = new SharedJsonLoad<ChatSpacesBody>(() =>
  fetchJson<ChatSpacesBody>('/api/v1/chat/spaces')
);

/** The page-wide shared `/api/v1/chat/dms` load. */
export const chatDMsLoad: SharedJsonLoad<ChatDMsBody> = new SharedJsonLoad<ChatDMsBody>(
  () => fetchJson<ChatDMsBody>('/api/v1/chat/dms', (ms) => chatDMsLoad.setCooldown(ms)),
  chatLoadClock,
  { singleFlight: true }
);
