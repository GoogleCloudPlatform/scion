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

type SSEClientEventMap = {
  update: CustomEvent<SSEUpdateEvent>;
  connected: CustomEvent<{ connectionId: string; subjects: string[] }>;
  disconnected: CustomEvent<void>;
  'handshake-failed': CustomEvent<void>;
  reconnecting: CustomEvent<{ attempt: number }>;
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
}

/** How long a hidden tab keeps its stream open (ptone/scion#5235). */
export const SSE_HIDDEN_CLOSE_MS = 60_000;
/** Upper bound of the first reconnect's full-jitter delay (ptone/scion#5236). */
export const SSE_FIRST_RECONNECT_JITTER_MS = 2_000;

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
  /** Armed while the tab is hidden; closes the stream when it fires. */
  private hiddenCloseTimer: ReturnType<typeof setTimeout> | null = null;
  /**
   * Whether the stream was closed because the tab stayed hidden. While set,
   * no retry is scheduled; the next openConnection (on return to the tab, or
   * connect()) clears it.
   */
  private hiddenClosed = false;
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
  }

  /**
   * Build the SSE URL with subscription subjects as query parameters.
   * Maps to the WatchRequest pattern.
   */
  private buildUrl(subjects: string[]): string {
    const params = subjects.map((s) => `sub=${encodeURIComponent(s)}`).join('&');
    return `${this.endpoint}?${params}`;
  }

  /**
   * Open a connection scoped to the given subjects.
   * Closes any existing connection first.
   */
  connect(subjects: string[]): void {
    this.disconnect();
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
    // hidden-tab close.
    this.hiddenClosed = false;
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

    // The hub closes a stream that reached its maximum age with
    // `event: superseded` and reason max_age (phase 1 of ptone/scion#5219).
    // Every stream of an instance can reach it in the same window, so it
    // takes the same jittered reopen as `reconnect`. Any other reason is not
    // handled here: when the hub then ends the stream, onerror sees a live
    // connection drop and reconnects through scheduleReconnect(true), within
    // 0-2 s. Phase 1 must handle the same-tab supersede case itself (a
    // reconnect with the same tab id would supersede the newer stream).
    this.eventSource.addEventListener('superseded', (event) => {
      if (es !== this.eventSource) return;
      let reason: unknown;
      try {
        reason = (JSON.parse(event.data as string) as { reason?: unknown })?.reason;
      } catch {
        return;
      }
      if (reason === 'max_age') onServerClose();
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
    // A retry already queued, a deliberate disconnect, or a stream closed
    // for a hidden tab cancels this one.
    if (this.reconnectTimer !== null || this.subjects.length === 0 || this.hiddenClosed) {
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
    this.onPageHide = (): void => this.markSuspended();
    document.addEventListener('visibilitychange', this.onVisibilityChange);
    if (typeof window !== 'undefined') {
      window.addEventListener('pageshow', this.onPageShow);
      window.addEventListener('pagehide', this.onPageHide);
      window.addEventListener('online', this.onOnline);
      window.addEventListener('offline', this.onOffline);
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
    }
    this.onPageShow = null;
    this.onPageHide = null;
    this.onOnline = null;
    this.onOffline = null;

    this.stopStaleCheck();
    this.clearResumeCheck();
    this.clearHiddenClose();
    this.hiddenClosed = false;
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
