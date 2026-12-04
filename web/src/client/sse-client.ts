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
 * SSE Client
 *
 * Manages an EventSource connection to the server's /events endpoint.
 * Subscriptions are declared as query parameters at connection time and
 * are immutable for the connection lifetime. To change subscriptions,
 * disconnect and reconnect with different subjects.
 *
 * Provides automatic reconnection with exponential backoff and
 * Last-Event-ID resume support (handled natively by EventSource).
 *
 * Reconnection retries indefinitely; a tab that becomes visible reconnects
 * immediately. The first retry after a server-initiated close (`reconnect`,
 * or `superseded` with reason max_age) or a drop of a live connection waits
 * a full-jitter delay, random(0, 2 s), so the clients of a restarting hub
 * instance do not all come back, and refetch their lists, in the same second.
 *
 * With the experiment web.sse_hidden_tab_close on, a tab hidden for 60 s
 * closes its stream and does not reconnect until it is shown again; the
 * reopen is reported as a drop and recovery, so listeners resync.
 *
 * A stream can also die without the browser noticing: after a mobile PWA
 * returns from the background, EventSource may still report OPEN although
 * nothing will ever arrive on it. The client therefore tracks when it last
 * heard from the server and replaces a connection that has gone silent for
 * longer than staleAfterMs (see onResume and isStale).
 */

import { dispatchTeardown } from '../utils/auth.js';
import { setPreferredTimeZone } from '../utils/time.js';
import { setPreselectRecommendedChoices } from './decision-preferences.js';
import { isFeatureEnabled, SSE_HIDDEN_TAB_CLOSE_FLAG } from '../utils/feature-flags.js';
import type { AuthMeResponse } from '../shared/types.js';
import { apiFetch } from './api.js';
import { loadPage } from './navigation.js';

/** Data shape for SSE 'update' events from the server */
export interface SSEUpdateEvent {
  subject: string;
  data: unknown;
}

/** Stream kind reported via the `kind` query parameter on `/events`. */
export type SSEStreamKind = 'view' | 'agent-feed' | 'terminal-metadata' | 'other';

/** Storage keys for stable browser and tab identifiers (ptone/scion#5231). */
export const BROWSER_ID_STORAGE_KEY = 'scion:sse:browser-id';
export const TAB_ID_STORAGE_KEY = 'scion:sse:tab-id';

let fallbackBrowserId: string | null = null;
let fallbackTabId: string | null = null;

function generateStreamId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID();
  }
  return `${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 12)}`;
}

/** Return the browser-profile UUID persisted in localStorage (with in-memory fallback). */
export function getSSEBrowserId(): string {
  try {
    if (typeof localStorage !== 'undefined') {
      const existing = localStorage.getItem(BROWSER_ID_STORAGE_KEY);
      if (existing) return existing;
      const created = generateStreamId();
      localStorage.setItem(BROWSER_ID_STORAGE_KEY, created);
      return created;
    }
  } catch {
    // Storage may be unavailable in private/sandboxed contexts.
  }
  if (!fallbackBrowserId) fallbackBrowserId = generateStreamId();
  return fallbackBrowserId;
}

/** Return the per-tab UUID persisted in sessionStorage (with in-memory fallback). */
export function getSSETabId(): string {
  try {
    if (typeof sessionStorage !== 'undefined') {
      const existing = sessionStorage.getItem(TAB_ID_STORAGE_KEY);
      if (existing) return existing;
      const created = generateStreamId();
      sessionStorage.setItem(TAB_ID_STORAGE_KEY, created);
      return created;
    }
  } catch {
    // Storage may be unavailable in private/sandboxed contexts.
  }
  if (!fallbackTabId) fallbackTabId = generateStreamId();
  return fallbackTabId;
}

/**
 * Generate and persist a new per-tab UUID (used when a visible tab is
 * superseded because browser tab duplication copied sessionStorage).
 */
export function regenerateSSETabId(): string {
  const created = generateStreamId();
  fallbackTabId = created;
  try {
    if (typeof sessionStorage !== 'undefined') {
      sessionStorage.setItem(TAB_ID_STORAGE_KEY, created);
    }
  } catch {
    // Ignore storage errors; fallbackTabId holds the new ID.
  }
  return created;
}

/** Reset in-memory fallback IDs (for unit tests). */
export function resetSSEIdentityForTest(): void {
  fallbackBrowserId = null;
  fallbackTabId = null;
}

type SSEClientEventMap = {
  update: CustomEvent<SSEUpdateEvent>;
  connected: CustomEvent<{ connectionId: string; subjects: string[] }>;
  disconnected: CustomEvent<void>;
  'handshake-failed': CustomEvent<void>;
  reconnecting: CustomEvent<{ attempt: number }>;
  paused: CustomEvent<{ paused: boolean }>;
  'poll-resync': CustomEvent<void>;
};

/** Injectable dependencies and timings, for tests. */
export interface SSEClientOptions {
  /** Random source in [0, 1) for reconnect jitter. Defaults to Math.random. */
  random?: () => number;
  /**
   * Whether a hidden tab closes its stream after hiddenCloseMs. Read each
   * time the tab is hidden. Defaults to the web.sse_hidden_tab_close
   * experiment.
   */
  hiddenCloseEnabled?: () => boolean;
  /** How long a tab stays hidden before its stream is closed. */
  hiddenCloseMs?: number;
  /** Upper bound of the full-jitter delay before the first reconnect. */
  firstReconnectJitterMs?: number;
  /** Override for soft page reload on `event: reconnect` with `reason: session_mode`. */
  reloadPage?: () => void;
  /** Stream kind sent as `kind` query param on `/events`. Defaults to `'other'`. */
  kind?: SSEStreamKind;
  /**
   * Whether to send the per-tab `tab` query param. Defaults to `true`.
   * Overflow batches of multi-stream consumers (e.g. TerminalMetadata) set
   * this to `false` so parallel batches do not supersede each other.
   */
  includeTabId?: boolean;
  /** Polling interval while paused due to per-user stream cap. Defaults to 60s. */
  capPollIntervalMs?: number;
}

/** How long a hidden tab keeps its stream open (ptone/scion#5235). */
export const SSE_HIDDEN_CLOSE_MS = 60_000;
/** Upper bound of the first reconnect's full-jitter delay (ptone/scion#5236). */
export const SSE_FIRST_RECONNECT_JITTER_MS = 2_000;
/** Polling interval while a tab is paused by the per-user stream cap (ptone/scion#5232). */
export const SSE_CAP_POLL_INTERVAL_MS = 60_000;

export class SSEClient extends EventTarget {
  private eventSource: EventSource | null = null;
  private reconnectAttempts = 0;
  /**
   * Bumped whenever the connection lifecycle changes. An async continuation
   * that captured an older value has been superseded and must not act.
   */
  private generation = 0;
  private baseReconnectDelay = 1000;
  /** Backoff cap while a drop still looks transient. */
  private fastReconnectCap = 30_000;
  /**
   * Backoff cap after fastReconnectAttempts failures.
   */
  private slowReconnectCap = 300_000;
  /** Attempts spent at the fast cap before the slow one takes over. */
  private fastReconnectAttempts = 10;
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
  private subjects: string[] = [];
  /**
   * Whether a connection has been live since the last drop was reported.
   * Guards the 'disconnected' event so listeners hear one drop per outage
   * rather than one per failed retry.
   */
  private connectionOpen = false;
  private onVisibilityChange: (() => void) | null = null;
  private onPageShow: ((event: PageTransitionEvent) => void) | null = null;
  private onOnline: (() => void) | null = null;
  private onOffline: (() => void) | null = null;
  private onPageHide: (() => void) | null = null;
  private onFocus: (() => void) | null = null;

  /**
   * How long a connection may stay silent before it is presumed dead. The
   * hub writes a heartbeat every 30s, so this allows two missed heartbeats
   * plus slack.
   */
  private staleAfterMs = 75_000;
  /**
   * The shortest absence after which a resume treats the stream as suspect.
   * Quick app switches (glancing at a notification, copying a code) last a
   * few seconds and the browser keeps the socket; past this, a mobile OS
   * may already have suspended the page and silently lost the stream.
   * Gating on the trip, not on when traffic last arrived, keeps a brief
   * switch from ever reconnecting a healthy idle feed.
   */
  private minSuspendMs = 15_000;
  /**
   * How often a visible tab checks the current connection for staleness.
   * The check only applies to a connection that has delivered a named
   * 'heartbeat' event, so it is armed by the first one and does nothing
   * (holds no timer) until the hub sends its heartbeat as an event rather
   * than a comment.
   */
  private staleCheckIntervalMs = 15_000;
  private staleCheckTimer: ReturnType<typeof setInterval> | null = null;
  /**
   * One deferred check, armed on a resume that came too soon to judge: the
   * connection was suspended but had not yet been silent for staleAfterMs.
   * It fires when that much silence would have passed, and is cancelled by
   * any new activity, by hiding again, and by disconnect().
   */
  private resumeCheckTimer: ReturnType<typeof setTimeout> | null = null;
  /** When anything last arrived from the server (open, event or heartbeat). */
  private lastActivityAt = 0;
  /**
   * Whether the current connection has delivered a 'heartbeat' event. The
   * hub's heartbeat is an SSE comment, which EventSource does not expose, so
   * silence on its own may just mean an idle stream. Only a server known to
   * send heartbeat events lets silence alone, while visible, condemn it.
   */
  private heartbeatSeen = false;
  /**
   * When the tab was last hidden or the device went offline, cleared once a
   * resume has been checked. An absence of minSuspendMs or more marks the
   * stream as suspect on resume, to be replaced if silent past staleAfterMs
   * (see onResume).
   */
  private suspendedAt: number | null = null;

  private readonly random: () => number;
  private readonly hiddenCloseEnabled: () => boolean;
  private readonly hiddenCloseMs: number;
  private readonly firstReconnectJitterMs: number;
  private readonly reloadPage: () => void;
  private kind: SSEStreamKind;
  private readonly includeTabId: boolean;
  private readonly capPollIntervalMs: number;
  /** Armed while the tab is hidden; closes the stream when it fires. */
  private hiddenCloseTimer: ReturnType<typeof setTimeout> | null = null;
  /**
   * Whether the stream was closed because the tab stayed hidden. While set,
   * no retry is scheduled; the next openConnection (on return to the tab, or
   * connect()) clears it.
   */
  private hiddenClosed = false;
  /**
   * Set when `event: superseded` with `reason: tab` arrives while the tab is
   * hidden: stay closed until the tab becomes visible again.
   */
  private tabSupersededWhileHidden = false;
  /**
   * Guards duplicate-tab recovery so a visible tab regenerates its tab ID and
   * reconnects at most once per live connection.
   */
  private tabRegeneratedSinceOpen = false;
  /**
   * Set when `event: superseded` with `reason: cap` arrives: live updates are
   * paused, no auto-reconnect runs, and a 60s visibility-gated poll refreshes
   * lists until the next navigation or tab focus.
   */
  private pausedForCap = false;
  private capPollTimer: ReturnType<typeof setInterval> | null = null;
  /**
   * Set when `event: reconnect` with `reason: session_mode` arrives while the
   * tab is hidden. Consumed on the next return to visibility so background tabs
   * do not keep a stale admin UI (ptone/scion#9074, design §4.8 step 5).
   */
  private pendingSessionModeReload = false;

  constructor(
    private readonly endpoint = '/events',
    options: SSEClientOptions = {}
  ) {
    super();
    this.random = options.random ?? ((): number => Math.random());
    this.hiddenCloseEnabled =
      options.hiddenCloseEnabled ?? ((): boolean => isFeatureEnabled(SSE_HIDDEN_TAB_CLOSE_FLAG));
    this.hiddenCloseMs = options.hiddenCloseMs ?? SSE_HIDDEN_CLOSE_MS;
    this.firstReconnectJitterMs = options.firstReconnectJitterMs ?? SSE_FIRST_RECONNECT_JITTER_MS;
    this.reloadPage =
      options.reloadPage ??
      ((): void => {
        if (typeof window !== 'undefined') window.location.reload();
      });
    this.kind = options.kind ?? 'other';
    this.includeTabId = options.includeTabId ?? true;
    this.capPollIntervalMs = options.capPollIntervalMs ?? SSE_CAP_POLL_INTERVAL_MS;
  }

  /** Update the stream kind sent on subsequent connections. */
  setKind(kind: SSEStreamKind): void {
    this.kind = kind;
  }

  /** Whether live updates are currently paused due to the per-user stream cap. */
  get isPaused(): boolean {
    return this.pausedForCap;
  }

  /**
   * Build the SSE URL with subscription subjects and stream identity query parameters.
   * Maps to the WatchRequest pattern plus phase-1 browser/tab/kind identity (ptone/scion#5231).
   */
  private buildUrl(subjects: string[]): string {
    const params = subjects.map((s) => `sub=${encodeURIComponent(s)}`);
    params.push(`browser=${encodeURIComponent(getSSEBrowserId())}`);
    if (this.includeTabId) {
      params.push(`tab=${encodeURIComponent(getSSETabId())}`);
    }
    params.push(`kind=${encodeURIComponent(this.kind)}`);
    return `${this.endpoint}?${params.join('&')}`;
  }

  /**
   * Open a connection scoped to the given subjects.
   * Closes any existing connection first.
   */
  connect(subjects: string[], kind?: SSEStreamKind): void {
    this.disconnect();
    if (kind !== undefined) {
      this.kind = kind;
    }
    this.subjects = subjects;
    this.reconnectAttempts = 0;
    this.openConnection();
  }

  /** Close and forget the current EventSource, if any. */
  private closeEventSource(): void {
    if (!this.eventSource) {
      return;
    }
    this.eventSource.close();
    this.eventSource = null;
  }

  private openConnection(): void {
    if (this.subjects.length === 0) {
      return;
    }

    this.watchVisibility();
    // Any reopen (shown again, a bfcache restore, connect()) ends a
    // hidden-tab close, hidden supersede, or cap-paused state.
    this.hiddenClosed = false;
    this.tabSupersededWhileHidden = false;
    this.clearCapPaused();
    // A connection opened while the tab is already hidden (a scope change in
    // a background tab) is subject to the same hidden-tab close.
    if (typeof document !== 'undefined' && document.visibilityState === 'hidden') {
      this.armHiddenClose();
    }

    // Any connection still held here would be orphaned by the assignment
    // below: nothing else tracks it, so disconnect() could not close it and
    // its onerror would tear down its own replacement.
    this.closeEventSource();

    this.generation++;
    const url = this.buildUrl(this.subjects);
    const es = new EventSource(url);
    this.eventSource = es;
    this.heartbeatSeen = false;
    this.stopStaleCheck();

    // Each handler bails unless es is still the client's current connection,
    // so a superseded connection cannot mutate state it no longer owns.
    es.onopen = () => {
      if (es !== this.eventSource) return;
      this.reconnectAttempts = 0;
      this.tabRegeneratedSinceOpen = false;
      this.connectionOpen = true;
      this.markActivity();
      console.info('[SSE] Connected');
      // The browser's own open signal. The server-sent "connected" event this
      // client also listens for is never emitted by the hub, so consumers that
      // need to know the stream is live (state.connected, the chat thread's
      // catch-up refetch) would otherwise never hear anything.
      this.dispatchEvent(
        new CustomEvent('connected', {
          detail: { connectionId: '', subjects: [...this.subjects] },
        })
      );
    };

    es.onerror = () => {
      if (es !== this.eventSource) return;
      const wasOpen = this.connectionOpen;
      this.connectionOpen = false;
      this.closeEventSource();

      // Once per live connection, not once per failed retry.
      if (wasOpen) {
        this.dispatchEvent(new CustomEvent('disconnected'));
      }

      // A handshake that never opened may have been rejected rather than
      // dropped - a 401, or a redirect to the login page after the session
      // was invalidated - so probe auth before retrying it forever. A
      // connection that was live and then failed is a network drop and goes
      // straight to backoff. readyState cannot make this distinction: per
      // spec a rejected handshake lands CLOSED and a mid-stream drop lands
      // CONNECTING, which is the opposite way round.
      if (!wasOpen) {
        this.dispatchEvent(new CustomEvent('handshake-failed'));
        void this.checkAuthAndReconnect();
      } else {
        // A live connection dropped: the hub instance may have gone away,
        // taking every client with it, so spread the first retry.
        this.scheduleReconnect(true);
      }
    };

    // Handle state update events from the server
    this.eventSource.addEventListener('update', (event) => {
      if (es !== this.eventSource) return;
      this.markActivity();
      try {
        const data = JSON.parse(event.data as string) as SSEUpdateEvent;
        this.dispatchEvent(new CustomEvent('update', { detail: data }));
      } catch (err) {
        console.error('[SSE] Failed to parse update event:', err);
      }
    });

    // Handle server-initiated reconnect (e.g. before a clean shutdown).
    // Report the gap immediately so snapshot consumers invalidate in-flight
    // work. Every client of the instance gets this at about the same time, so
    // the reopen waits a full-jitter delay rather than happening at once.
    const onServerClose = (): void => {
      if (es !== this.eventSource) return;
      if (this.connectionOpen) {
        this.connectionOpen = false;
        this.dispatchEvent(new CustomEvent('disconnected'));
      }
      this.reconnectAttempts = 0;
      es.close();
      this.eventSource = null;
      this.scheduleReconnect(true);
    };
    this.eventSource.addEventListener('reconnect', (event) => {
      if (es !== this.eventSource) return;
      let reason: unknown;
      try {
        const raw: unknown = event.data;
        if (typeof raw === 'string' && raw.length > 0) {
          reason = (JSON.parse(raw) as { reason?: unknown })?.reason;
        }
      } catch {
        // Plain reconnect without JSON reason payload.
      }
      if (reason === 'session_mode') {
        if (typeof document !== 'undefined' && document.visibilityState === 'visible') {
          this.reloadForSessionMode();
          return;
        }
        this.pendingSessionModeReload = true;
      }
      onServerClose();
    });

    // Handle server-initiated supersede events (phase 1 of ptone/scion#5219):
    // - max_age: jittered reconnect.
    // - tab: hidden tab stays closed until visible; visible tab regenerates
    //   its tab ID and reconnects once (browser tab duplication copies
    //   sessionStorage; ptone/scion#5231).
    // - cap: do not auto-reconnect; enter paused state with 60s visible poll
    //   and resume on next navigation or focus (ptone/scion#5232).
    this.eventSource.addEventListener('superseded', (event) => {
      if (es !== this.eventSource) return;
      let reason: unknown;
      try {
        reason = (JSON.parse(event.data as string) as { reason?: unknown })?.reason;
      } catch {
        return;
      }
      if (reason === 'max_age') {
        onServerClose();
        return;
      }
      if (reason === 'tab') {
        this.generation++;
        if (this.reconnectTimer !== null) {
          clearTimeout(this.reconnectTimer);
          this.reconnectTimer = null;
        }
        this.stopStaleCheck();
        this.clearResumeCheck();
        es.close();
        this.eventSource = null;
        if (this.connectionOpen) {
          this.connectionOpen = false;
          this.dispatchEvent(new CustomEvent('disconnected'));
        }
        if (typeof document !== 'undefined' && document.visibilityState === 'hidden') {
          this.tabSupersededWhileHidden = true;
          return;
        }
        if (!this.tabRegeneratedSinceOpen) {
          this.tabRegeneratedSinceOpen = true;
          regenerateSSETabId();
          this.reconnectAttempts = 0;
          this.scheduleReconnect(true);
        }
        return;
      }
      if (reason === 'cap') {
        this.enterCapPaused();
      }
    });

    // A heartbeat sent as a named event (not a comment) is visible here and
    // proves the stream is alive while idle.
    this.eventSource.addEventListener('heartbeat', () => {
      if (es !== this.eventSource) return;
      this.heartbeatSeen = true;
      this.startStaleCheck();
      this.markActivity();
    });

    // Handle initial connection acknowledgement
    this.eventSource.addEventListener('connected', (event) => {
      if (es !== this.eventSource) return;
      this.markActivity();
      try {
        const data = JSON.parse(event.data as string) as {
          connectionId: string;
          subjects: string[];
        };
        console.info('[SSE] Connection established:', data.connectionId);
        this.dispatchEvent(new CustomEvent('connected', { detail: data }));
      } catch (err) {
        console.error('[SSE] Failed to parse connected event:', err);
      }
    });
  }

  /**
   * Check whether the session is still valid before reconnecting.
   * If the session was invalidated (e.g. signing key rotation),
   * redirect to the login page instead of retrying.
   */
  private async checkAuthAndReconnect(): Promise<void> {
    const generation = this.generation;
    try {
      const authUrl = this.endpoint.startsWith('/')
        ? '/auth/me'
        : new URL('auth/me', this.endpoint).href;
      const resp = await apiFetch(authUrl, { authErrors: 'caller' });
      if (generation !== this.generation) return;
      if (resp.status === 401 || resp.redirected) {
        console.warn('[SSE] Session expired, redirecting to login');
        // Dispose terminal sessions before navigating to login so no hidden
        // active terminals survive the transition.
        dispatchTeardown('auth-expired');
        const returnTo = encodeURIComponent(window.location.pathname);
        loadPage(`/login?error=session_expired&returnTo=${returnTo}`);
        return;
      }
      // Review R1-6: this reconnect check already fetches /auth/me live, so
      // it is also the place a preference changed in another tab or on
      // another device reaches a long-lived tab — refresh the effective-zone
      // store (and the decision-card preference) from the same response instead of leaving it stale until some
      // unrelated render.
      if (resp.ok) {
        try {
          const data = (await resp.json()) as AuthMeResponse;
          setPreferredTimeZone(data.preferences?.timezone);
          setPreselectRecommendedChoices(data.preferences?.preselectRecommendedChoices);
        } catch {
          // Malformed/non-JSON body — not this check's concern.
        }
      }
    } catch {
      // Network error — fall through to normal reconnect.
    }
    // A connect(), reconnectNow() or disconnect() during the await has already
    // decided what happens next; scheduling here would race it.
    if (generation !== this.generation) {
      return;
    }
    this.scheduleReconnect();
  }

  /**
   * Queue the next connection attempt with exponential backoff.
   *
   * fullJitter marks the first attempt after a server-initiated close or a
   * drop of a live connection: it waits random(0, firstReconnectJitterMs)
   * instead (ptone/scion#5236). Later attempts keep the proportional jitter.
   */
  private scheduleReconnect(fullJitter = false): void {
    // A retry already queued, a deliberate disconnect, a hidden-tab close/supersede,
    // or a cap-paused tab cancels this one.
    if (
      this.reconnectTimer !== null ||
      this.subjects.length === 0 ||
      this.hiddenClosed ||
      this.tabSupersededWhileHidden ||
      this.pausedForCap
    ) {
      return;
    }

    const delay =
      fullJitter && this.reconnectAttempts === 0
        ? this.random() * this.firstReconnectJitterMs
        : this.backoffDelay();
    this.reconnectAttempts++;

    console.info(
      `[SSE] Reconnecting in ${Math.round(delay)}ms (attempt ${this.reconnectAttempts})`
    );
    this.dispatchEvent(
      new CustomEvent('reconnecting', { detail: { attempt: this.reconnectAttempts } })
    );

    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = null;
      this.openConnection();
    }, delay);
  }

  /**
   * The exponential backoff for the current attempt, with proportional
   * jitter (up to 10 percent either way), so open tabs spread out at every
   * cap rather than clustering within a fixed 500ms window.
   */
  private backoffDelay(): number {
    const cap =
      this.reconnectAttempts < this.fastReconnectAttempts
        ? this.fastReconnectCap
        : this.slowReconnectCap;
    const base = Math.min(cap, this.baseReconnectDelay * 2 ** this.reconnectAttempts);
    return base + (this.random() * 2 - 1) * base * 0.1;
  }

  /**
   * Cancel any pending backoff and connect immediately.
   */
  private reconnectNow(): void {
    if (this.subjects.length === 0) {
      return;
    }

    // Leave an open connection or in-flight handshake to resolve on its own.
    const readyState = this.eventSource?.readyState;
    if (readyState === EventSource.OPEN || readyState === EventSource.CONNECTING) {
      return;
    }

    // Restart the backoff from the shortest delay.
    this.reconnectAttempts = 0;
    if (this.reconnectTimer !== null) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
    if (this.eventSource) {
      this.eventSource.close();
      this.eventSource = null;
    }
    this.openConnection();
  }

  private markActivity(): void {
    this.lastActivityAt = Date.now();
    this.clearResumeCheck();
  }

  private clearResumeCheck(): void {
    if (this.resumeCheckTimer !== null) {
      clearTimeout(this.resumeCheckTimer);
      this.resumeCheckTimer = null;
    }
  }

  /**
   * Re-check a resumed connection once it has been silent for staleAfterMs.
   * The suspension already makes it suspect, so silence alone then condemns
   * it; any traffic before then clears this check (markActivity).
   */
  private scheduleResumeCheck(): void {
    this.clearResumeCheck();
    const delay = Math.max(0, this.lastActivityAt + this.staleAfterMs - Date.now()) + 1;
    this.resumeCheckTimer = setTimeout(() => {
      this.resumeCheckTimer = null;
      if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return;
      if (this.isSilent()) this.reconnectStale();
    }, delay);
  }

  /** Whether nothing has arrived for longer than staleAfterMs. */
  private isSilent(): boolean {
    return Date.now() - this.lastActivityAt > this.staleAfterMs;
  }

  /**
   * Whether silence alone condemns the open connection: only once it is
   * known to send heartbeat events, so an idle stream in a tab that stayed
   * in view is left alone.
   */
  private isStale(): boolean {
    return this.heartbeatSeen && this.isSilent();
  }

  /**
   * Replace a connection the browser still reports as open but that has
   * gone silent. Reported as a drop so listeners resync once it reopens.
   * The replacement starts CONNECTING, which every trigger here skips, so
   * at most one reconnect is in flight; a failed handshake falls back to
   * the normal auth probe and backoff.
   */
  private reconnectStale(): void {
    if (!this.connected || this.reconnectTimer !== null) return;
    console.info('[SSE] Connection silent, reconnecting');
    if (this.connectionOpen) {
      this.connectionOpen = false;
      this.dispatchEvent(new CustomEvent('disconnected'));
    }
    this.clearResumeCheck();
    this.closeEventSource();
    this.openConnection();
  }

  /**
   * Called when the tab is shown, the page is restored, or the network
   * returns. A dead connection reconnects immediately, not after whatever
   * backoff was pending. An open one is replaced if it has gone stale, or,
   * after an absence long enough that the page may have been suspended, if
   * it has been silent for staleAfterMs - now, or once that much silence
   * has passed.
   */
  private onResume(): void {
    if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return;
    if (this.subjects.length === 0) return;
    const tripMs = this.suspendedAt === null ? 0 : Date.now() - this.suspendedAt;
    this.suspendedAt = null;
    if (this.connected) {
      if (this.isStale()) {
        this.reconnectStale();
      } else if (tripMs >= this.minSuspendMs) {
        if (this.isSilent()) {
          this.reconnectStale();
        } else {
          // Too soon to tell: traffic arrived shortly before or during the
          // absence. Look again once the silence would count as stale.
          this.scheduleResumeCheck();
        }
      }
    } else {
      // A stream the browser closed while the page was frozen (a bfcache
      // restore) never fired an error, so the drop was never reported.
      // Report it, as onerror would have, so listeners resync on reopen.
      if (this.connectionOpen) {
        this.connectionOpen = false;
        this.dispatchEvent(new CustomEvent('disconnected'));
      }
      this.reconnectNow();
    }
  }

  private markSuspended(): void {
    this.clearResumeCheck();
    if (this.suspendedAt === null) this.suspendedAt = Date.now();
  }

  /**
   * Start the hidden-tab countdown (ptone/scion#5235) when the experiment is
   * on. Hiding again while it runs does not restart it.
   */
  private armHiddenClose(): void {
    if (this.hiddenCloseTimer !== null || this.hiddenClosed || this.subjects.length === 0) return;
    if (!this.hiddenCloseEnabled()) return;
    this.hiddenCloseTimer = setTimeout(() => {
      this.hiddenCloseTimer = null;
      this.closeForHiddenTab();
    }, this.hiddenCloseMs);
  }

  private clearHiddenClose(): void {
    if (this.hiddenCloseTimer !== null) {
      clearTimeout(this.hiddenCloseTimer);
      this.hiddenCloseTimer = null;
    }
  }

  /**
   * Close the stream of a tab that has stayed hidden, and stop every retry
   * until it is shown again. Reported as a drop, so the reopen on return is
   * a recovery and listeners resync (agents-resync, terminal metadata
   * refetch). The resume listeners stay registered to notice the return.
   */
  private closeForHiddenTab(): void {
    if (typeof document !== 'undefined' && document.visibilityState === 'visible') return;
    if (this.subjects.length === 0) return;
    console.info('[SSE] Tab hidden, closing the stream until it is shown');
    // Supersede an in-flight auth probe, which would otherwise reconnect.
    this.generation++;
    this.hiddenClosed = true;
    if (this.reconnectTimer !== null) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
    this.stopStaleCheck();
    this.clearResumeCheck();
    this.closeEventSource();
    if (this.connectionOpen) {
      this.connectionOpen = false;
      this.dispatchEvent(new CustomEvent('disconnected'));
    }
  }

  /**
   * Check a visible tab's connection for staleness every so often. Armed by
   * the connection's first heartbeat event; a new connection disarms it.
   */
  private startStaleCheck(): void {
    if (this.staleCheckTimer !== null) return;
    this.staleCheckTimer = setInterval(() => {
      if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return;
      if (this.isStale()) this.reconnectStale();
    }, this.staleCheckIntervalMs);
  }

  private enterCapPaused(): void {
    console.info(
      '[SSE] Per-user stream cap reached, pausing live updates until focus or navigation'
    );
    this.generation++;
    if (this.reconnectTimer !== null) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
    this.stopStaleCheck();
    this.clearResumeCheck();
    this.closeEventSource();
    if (this.connectionOpen) {
      this.connectionOpen = false;
      this.dispatchEvent(new CustomEvent('disconnected'));
    }
    if (!this.pausedForCap) {
      this.pausedForCap = true;
      this.dispatchEvent(new CustomEvent('paused', { detail: { paused: true } }));
    }
    this.startCapPoll();
  }

  private clearCapPaused(): void {
    this.stopCapPoll();
    if (this.pausedForCap) {
      this.pausedForCap = false;
      this.dispatchEvent(new CustomEvent('paused', { detail: { paused: false } }));
    }
  }

  private startCapPoll(): void {
    if (this.capPollTimer !== null) return;
    this.capPollTimer = setInterval(() => {
      if (!this.pausedForCap || this.subjects.length === 0) return;
      if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return;
      this.dispatchEvent(new CustomEvent('poll-resync'));
    }, this.capPollIntervalMs);
  }

  private stopCapPoll(): void {
    if (this.capPollTimer !== null) {
      clearInterval(this.capPollTimer);
      this.capPollTimer = null;
    }
  }

  private stopStaleCheck(): void {
    if (this.staleCheckTimer !== null) {
      clearInterval(this.staleCheckTimer);
      this.staleCheckTimer = null;
    }
  }

  /**
   * Tear down the active stream and all timers before reloading for a
   * session_mode change, while keeping subjects and resume listeners intact
   * so the client can recover on the next resume if a beforeunload guard
   * cancels the reload.
   */
  private reloadForSessionMode(): void {
    this.pendingSessionModeReload = false;
    this.generation++;
    if (this.reconnectTimer !== null) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
    this.stopStaleCheck();
    this.clearResumeCheck();
    this.clearHiddenClose();
    this.closeEventSource();
    this.reloadPage();
  }

  /**
   * Reconnect as soon as the tab is shown, not after whatever backoff was
   * pending when it was hidden. Mobile browsers suspend a backgrounded tab and
   * close its connections, so the feed is usually dead on return - or, worse,
   * still reports OPEN while nothing arrives, which onResume catches.
   */
  private watchVisibility(): void {
    if (this.onVisibilityChange || typeof document === 'undefined') {
      return;
    }
    this.onVisibilityChange = (): void => {
      if (document.visibilityState === 'visible') {
        this.clearHiddenClose();
        if (this.pendingSessionModeReload) {
          this.reloadForSessionMode();
          return;
        }
        // A stream closed for the hidden tab is not connected, so onResume
        // reopens it at once with a fresh backoff.
        this.onResume();
      } else {
        this.markSuspended();
        this.armHiddenClose();
      }
    };
    // Every load fires pageshow; only a restore from the back/forward cache
    // (persisted) is a return to a page that was frozen.
    this.onPageShow = (event: PageTransitionEvent): void => {
      if (event.persisted) {
        if (this.pendingSessionModeReload) {
          this.reloadForSessionMode();
          return;
        }
        this.onResume();
      }
    };
    this.onOnline = (): void => this.onResume();
    this.onOffline = (): void => this.markSuspended();
    this.onPageHide = (): void => {
      this.markSuspended();
      // Close the EventSource promptly on page hide/navigation so the browser
      // sends FIN instead of leaving the stream open behind a proxy
      // (ptone/scion#5109). Keep connectionOpen intact so a bfcache pageshow
      // restore still reports disconnected and resyncs via onResume().
      this.closeEventSource();
    };
    this.onFocus = (): void => {
      if (this.pausedForCap && this.subjects.length > 0) {
        this.onResume();
      }
    };
    document.addEventListener('visibilitychange', this.onVisibilityChange);
    if (typeof window !== 'undefined') {
      window.addEventListener('pageshow', this.onPageShow);
      window.addEventListener('pagehide', this.onPageHide);
      window.addEventListener('online', this.onOnline);
      window.addEventListener('offline', this.onOffline);
      window.addEventListener('focus', this.onFocus);
    }
  }

  /**
   * Close the SSE connection and cancel any pending reconnection.
   *
   * Also drops the resume listeners (visibilitychange, pageshow, pagehide,
   * online, offline) and the staleness timers: they hold a reference to this
   * client, and left behind they would reopen a connection the caller just
   * tore down. connect() re-registers them, so a disconnected client stays
   * reusable.
   */
  disconnect(): void {
    // Supersede any in-flight auth probe, which would otherwise schedule a
    // reconnect for a client the caller just tore down.
    this.generation++;

    if (this.reconnectTimer !== null) {
      clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }

    if (this.onVisibilityChange) {
      document.removeEventListener('visibilitychange', this.onVisibilityChange);
      this.onVisibilityChange = null;
    }
    if (typeof window !== 'undefined') {
      if (this.onPageShow) window.removeEventListener('pageshow', this.onPageShow);
      if (this.onPageHide) window.removeEventListener('pagehide', this.onPageHide);
      if (this.onOnline) window.removeEventListener('online', this.onOnline);
      if (this.onOffline) window.removeEventListener('offline', this.onOffline);
      if (this.onFocus) window.removeEventListener('focus', this.onFocus);
    }
    this.onPageShow = null;
    this.onPageHide = null;
    this.onOnline = null;
    this.onOffline = null;
    this.onFocus = null;

    this.stopStaleCheck();
    this.clearResumeCheck();
    this.clearHiddenClose();
    this.clearCapPaused();
    this.hiddenClosed = false;
    this.tabSupersededWhileHidden = false;
    this.tabRegeneratedSinceOpen = false;
    this.pendingSessionModeReload = false;
    this.heartbeatSeen = false;
    this.suspendedAt = null;

    this.closeEventSource();

    this.subjects = [];
    this.reconnectAttempts = 0;
    this.connectionOpen = false;
  }

  /** Whether the connection is currently open */
  get connected(): boolean {
    return this.eventSource?.readyState === EventSource.OPEN;
  }

  /** Current subscription subjects */
  get currentSubjects(): string[] {
    return this.subjects;
  }

  /** Number of reconnect attempts since last successful connection */
  get reconnectAttemptCount(): number {
    return this.reconnectAttempts;
  }

  // Typed addEventListener overloads
  addEventListener<K extends keyof SSEClientEventMap>(
    type: K,
    listener: (ev: SSEClientEventMap[K]) => void,
    options?: boolean | AddEventListenerOptions
  ): void;
  addEventListener(
    type: string,
    listener: EventListenerOrEventListenerObject,
    options?: boolean | AddEventListenerOptions
  ): void;
  addEventListener(
    type: string,
    listener: EventListenerOrEventListenerObject | ((ev: CustomEvent) => void),
    options?: boolean | AddEventListenerOptions
  ): void {
    super.addEventListener(type, listener as EventListenerOrEventListenerObject, options);
  }
}
