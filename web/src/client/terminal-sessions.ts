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

import type { Agent } from '../shared/types.js';
import { isTerminalAvailable } from '../shared/types.js';
import { apiErrorMessageFromBody, apiFetch, extractApiError } from './api.js';
import { TerminalMetadata } from './terminal-metadata.js';
import { AGENT_STOPPED_CLOSE_REASON, classifyPtyClose, PTY_CLOSE } from './terminal-close-codes.js';

/** Supplied by authenticated bootstrap, never by a terminal route or peer message. */
export interface TerminalScope {
  readonly hubUrl: string; // HTTP(S) origin plus deployment base path
  readonly accountId: string;
}

export type TerminalConnectionState =
  // Restored (from the persisted terminal list), not yet connected. No
  // socket or renderer has ever been allocated for
  // this entry. Connects when it becomes frontmost (Session.setFrontmost)
  // or on an explicit connect() call, exactly like a fresh open() — from
  // that point on 'idle' never recurs for this session.
  'idle' | 'loading' | 'connecting' | 'connected' | 'disconnected' | 'unavailable' | 'closed';

/**
 * Classifies the cause of a disconnection or unavailability so the UI
 * can present appropriate feedback and enable/disable the reconnect action.
 */
export type TerminalDisconnectReason =
  | 'network' // WebSocket closed with a retriable code
  | 'detached' // Close code 1000 — a tmux client detached; the session still exists
  | 'session-ended' // Close code 4410 — the tmux session no longer exists
  | 'auth-401' // 401 Unauthorized from preflight, agent fetch, or close code 4401
  | 'auth-403' // 403 Forbidden from preflight or close code 4403
  | 'not-found' // 404 — agent may be deleted, or close code 4404
  | 'agent-offline' // Agent activity is offline
  | 'agent-phase' // Agent phase prevents terminal (not running/stopping)
  | 'agent-stopped' // SSE reported agent stopped (phase change)
  | 'agent-deleted' // SSE reported agent deleted
  | 'server-error' // 5xx or unclassified HTTP error
  | 'attach-unsupported' // Preflight 503 runtime_attach_unsupported (no path to the terminal)
  | 'connect-error' // WebSocket onerror before open
  | null; // No disconnect (connected, loading, or clean close)

/**
 * Disconnect reasons that mean "unavailable because of the agent's own
 * state", any of which re-arm auto-reconnect once the agent is confirmed
 * running again. The WebSocket close usually reaches the client before SSE
 * reports the phase change, so the session's own attempt often already
 * classified itself as 'agent-phase'/'agent-offline' by the time SSE's
 * stopped event arrives — not just the 'agent-stopped' that
 * markUnavailable() sets.
 */
export const AGENT_UNAVAILABLE_REASONS: ReadonlySet<TerminalDisconnectReason> = new Set([
  'agent-stopped',
  'agent-phase',
  'agent-offline',
]);

/**
 * Shared copy for the agent-stopped unavailable state. Used by both the
 * close-frame-driven path (Session's onclose) and the SSE-driven path
 * (terminal-workspace-root.ts's markUnavailable call) so the two cannot
 * drift apart.
 */
export const AGENT_STOPPED_MESSAGE = 'Agent has stopped.';

export interface TerminalSize {
  readonly cols: number;
  readonly rows: number;
}

/** Serializable view state; transport and renderer handles stay private. */
export interface TerminalSessionState {
  readonly key: string;
  readonly agentId: string;
  readonly generation: number;
  readonly connection: TerminalConnectionState;
  readonly agent: Agent | null;
  readonly error: string | null;
  readonly disconnectReason: TerminalDisconnectReason;
  readonly lastSize: TerminalSize | null;
  /**
   * True once a reconnect attempt (automatic or manual) has failed after this
   * session was previously connected. While true, no further automatic
   * attempt runs until the pane spends BACKGROUND_RESET_MS in the
   * background, or a manual Reconnect succeeds. Cleared optimistically
   * whenever a new attempt starts.
   */
  readonly reconnectFailed: boolean;
  /**
   * True when the failed attempt above was manually triggered (the user
   * clicked Reconnect), as opposed to an automatic foreground attempt. Only
   * meaningful while reconnectFailed is true.
   */
  readonly reconnectFailedManual: boolean;
  /**
   * Epoch milliseconds of the most recent PTY `data` frame received on this
   * session (throttled via OUTPUT_ACTIVITY_THROTTLE_MS), or `null` if no PTY
   * output has been observed yet.
   */
  readonly lastOutputAt: number | null;
}

/**
 * Minimum interval between published `lastOutputAt` state updates while a
 * terminal is streaming output. Leading-edge updates fire immediately so the
 * rail reacts promptly when a quiet terminal wakes up; rapid bursts emit at
 * most one trailing update after the window so heavy output does not thrash
 * subscribers or DOM re-sorting.
 */
export const OUTPUT_ACTIVITY_THROTTLE_MS = 1000;

/** One renderer per session. It continues parsing bytes even when hidden. */
export interface TerminalResources {
  write(bytes: Uint8Array): void;
  size(): TerminalSize;
  /** Clear the prior screen only after a reconnect socket opens successfully. */
  reset(): void;
  dispose(): void;
}

/**
 * Check signal after every await before mutating UI. If resources were allocated,
 * either clean them up on abort or return their adapter for session disposal.
 * Successful initialization is retained until close, including across reconnects.
 */
export type TerminalResourceInitializer = (
  agent: Agent,
  signal: AbortSignal
) => Promise<TerminalResources>;

export interface TerminalSession {
  readonly state: TerminalSessionState;
  /** True when a reconnect attempt is in progress; UI can use this to disable repeated clicks. */
  readonly reconnecting: boolean;
  /** Immediately reports current state; returns an unsubscribe function. */
  subscribe(listener: (state: TerminalSessionState) => void): () => void;
  /** Explicit attach/reconnect. Shared promise resolves after socket setup, not handshake. */
  connect(): Promise<void>;
  /**
   * Mark this session as unavailable due to an external signal (SSE agent-stopped/deleted).
   * Sets the connection state and disconnect reason without disrupting transport.
   */
  markUnavailable(reason: 'agent-stopped' | 'agent-deleted', message: string): void;
  /**
   * Foreground-only auto-reconnect. Called by the renderer whenever this
   * pane's effective visibility changes: pane setVisible(true/false), the
   * workspace shown/hidden, or the document visibilitychange event.
   * "Frontmost" is the AND of all three. A false -> true transition attempts
   * a reconnect if this session is armed (disconnected with a retriable
   * cause, or the agent restarted after being stopped) and not already
   * blocked by a prior failed attempt.
   */
  setFrontmost(frontmost: boolean): void;
  /**
   * SSE reported the agent's phase returned to running while this session
   * was unavailable due to the agent's own state: agent-stopped,
   * agent-phase, or agent-offline (the WebSocket drop usually reaches the
   * client before SSE's stopped event, so the session's own attempt often
   * already classified itself as agent-phase/agent-offline). Re-arms
   * auto-reconnect: it fires immediately if the pane is already frontmost,
   * otherwise on the next foregrounding.
   *
   * Only takes effect once this session has independently observed the
   * agent actually down (via noteAgentDown() or a markUnavailable('agent-stopped')
   * call, which also records it) since its last attempt. A WebSocket close
   * carrying an agent-stopped reason can reach the client before SSE's own
   * view of the agent catches up with the crash, so a metadata snapshot
   * that still says "running" right after that close is not proof the agent
   * is back — it is proof SSE has not seen the crash yet. Without this
   * gate, every such stale snapshot would dial and immediately fail again
   * at the broker's own open-time check (ptone/scion#2096).
   */
  noteAgentAvailable(): void;
  /**
   * Records that this session has independently observed the agent's own
   * state as down (SSE phase stopped/error), regardless of the session's
   * current connection state. Callers should invoke this whenever they see
   * that signal, even when the session is already 'unavailable' for the
   * same reason (so markUnavailable() itself is a no-op) — this is exactly
   * the case a WebSocket close carrying an agent-stopped reason produces
   * before SSE catches up. Required before noteAgentAvailable() will act on
   * a later "running again" signal; consumed (cleared) at the start of the
   * next attempt, manual or automatic.
   */
  noteAgentDown(): void;
  /**
   * Arms a single automatic connect attempt when the agent next becomes
   * available (`noteAgentAvailable()`), even if this session has never
   * connected before (e.g. opened directly on a suspended agent and resumed
   * from the terminal pane). Consumed on the first attempt, or cleared by
   * `disarmResumeConnect()`, `markUnavailable()`, or `close()`.
   */
  armResumeConnect(): void;
  /** Cancels a pending `armResumeConnect()` without touching transport state. */
  disarmResumeConnect(): void;
  /** Immediate transport write, including xterm protocol responses. Never queues input. */
  sendData(data: string): boolean;
  resize(cols: number, rows: number): void;
  /**
   * 'explicit' (the default) sends the tmux detach key before closing.
   * 'navigation' closes without it, for sessions leaving this window: the
   * coordinator's relinquish when the terminals move to another window, and
   * terminal-move discarding sessions after a failed move. Retained
   * workspace navigation never closes a session.
   */
  close(reason?: 'explicit' | 'navigation'): void;
}

export type TerminalRegistryListener = (sessions: readonly TerminalSession[]) => void;

const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

/**
 * Foreground-only reconnect tuning. No backoff, no attempt cap: exactly one
 * attempt per foregrounding.
 */
const HEARTBEAT_INTERVAL_MS = 20_000;
const HEARTBEAT_TIMEOUT_MS = 10_000;
const BACKGROUND_RESET_MS = 2 * 60_000;
/** Browsers always fire `close` after `error`; this is a defensive fallback only. */
const CONNECT_ERROR_FALLBACK_MS = 1_000;
/**
 * The Hub upgrades the socket before it knows whether the broker stream
 * opened, so a socket can go straight from onopen to a close code without
 * ever proving the stream is live. Bounds how long a reconnect attempt
 * waits, after onopen, for the first data frame before it ends in
 * 'disconnected'.
 */
const FIRST_FRAME_TIMEOUT_MS = 10_000;
/**
 * The same bound for the initial connect, before the session has ever
 * connected. Longer, because the Hub's OpenStream is fire-and-forget: time
 * to first byte is the broker's exec plus `tmux attach-session`, and a cold
 * sandbox exec or a loaded host can legitimately take well over 10s on the
 * very first attach. Once a session has connected, the agent has shown it
 * can serve within a normal window, so reconnects use FIRST_FRAME_TIMEOUT_MS.
 */
const INITIAL_FIRST_FRAME_TIMEOUT_MS = 60_000;
/**
 * Bounds how long any attempt waits for onopen once its socket is created.
 * The preflight has already reached the Hub, and the upgrade does not wait
 * for the broker stream, so a socket that has not opened by then is not
 * going to.
 */
const OPEN_TIMEOUT_MS = 10_000;
/**
 * Upper bound of the full-jitter delay before the automatic reconnect after
 * a 4503 close (a planned relay restart or drain). Many panes are closed
 * together in that case; a delay drawn uniformly from [0, this] spreads
 * their redials instead of sending them all at once. Matches the relay's
 * default GoAway.reconnect_after_ms.
 */
export const PROMPT_RECONNECT_MAX_DELAY_MS = 5_000;
/**
 * Error code of a preflight 503 that means the hub has no path to the
 * agent's terminal (mirrors wsprotocol.ErrCodeRuntimeAttachUnsupported).
 */
const ATTACH_UNSUPPORTED_ERROR_CODE = 'runtime_attach_unsupported';
/** Shown for a no-path preflight 503 whose body carries no message. */
const NO_PATH_MESSAGE =
  'Attach is not supported for this agent: its runtime has no attach, and the agent has no session that serves a terminal.';

/** Injectable dependencies for tests. */
export interface TerminalRegistryOptions {
  /** Returns a number in [0, 1), like Math.random. */
  readonly random?: () => number;
}

/** Document-local registry. Browser ownership and UI selection belong to the coordinator. */
export class TerminalSessionRegistry {
  private readonly sessions = new Map<string, Session>();
  private readonly listeners = new Set<TerminalRegistryListener>();
  private readonly hubUrl: string;
  private readonly accountId: string;
  readonly metadata: TerminalMetadata;
  private disposed = false;
  private readonly random: () => number;

  constructor(scope: TerminalScope, options: TerminalRegistryOptions = {}) {
    this.random = options.random ?? Math.random;
    const url = new URL(scope.hubUrl);
    if (
      !['http:', 'https:'].includes(url.protocol) ||
      url.username ||
      url.password ||
      url.search ||
      url.hash
    ) {
      throw new Error('Terminal scope requires an HTTP(S) hub origin and base path.');
    }
    if (!scope.accountId.trim()) throw new Error('Authenticated terminal account required.');
    this.hubUrl = url.href.replace(/\/+$/, '') + '/';
    this.accountId = scope.accountId;
    this.metadata = new TerminalMetadata(this.hubUrl);
  }

  /**
   * Registers synchronously before any asynchronous work. Existing entries
   * never rebind/reconnect (options is ignored when returning an existing
   * session). options.deferConnect creates the entry in the 'idle' state
   * without calling connect() — no socket or renderer is allocated until the
   * session becomes frontmost or connect() is called explicitly.
   */
  open(
    agentId: string,
    initialize: TerminalResourceInitializer,
    options?: { deferConnect?: boolean }
  ): TerminalSession {
    if (this.disposed) throw new Error('Terminal registry is disposed.');
    if (!uuid.test(agentId)) throw new Error('Terminal requires an agent UUID.');
    const id = agentId.toLowerCase();
    const existing = this.sessions.get(id);
    if (existing) return existing;
    const key = JSON.stringify([this.hubUrl, this.accountId, id]);
    const deferConnect = options?.deferConnect ?? false;
    const session = new Session(
      key,
      id,
      this.hubUrl,
      initialize,
      () => {
        if (this.sessions.get(id) === session) {
          this.sessions.delete(id);
          this.metadata.release(id);
          this.notify();
        }
      },
      (agent) => this.metadata.seed(id, agent),
      deferConnect,
      this.random
    );
    this.sessions.set(id, session);
    this.metadata.retain(id);
    this.notify();
    if (!deferConnect) void session.connect();
    return session;
  }

  /** Final account/document teardown; never used for mode or route changes. */
  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    const errors: unknown[] = [];
    for (const session of this.sessions.values()) {
      try {
        session.close();
      } catch (error) {
        errors.push(error);
      }
    }
    this.metadata.dispose();
    if (errors.length) throw new AggregateError(errors, 'Terminal disposal failed.');
  }

  list(): readonly TerminalSession[] {
    return [...this.sessions.values()];
  }

  /** Collection changes only; individual connection state remains session-owned. */
  subscribe(listener: TerminalRegistryListener): () => void {
    this.listeners.add(listener);
    listener(this.list());
    return () => {
      this.listeners.delete(listener);
    };
  }

  private notify(): void {
    const sessions = this.list();
    for (const listener of this.listeners) listener(sessions);
  }
}

class Session implements TerminalSession {
  private snapshot: TerminalSessionState;
  private readonly listeners = new Set<(state: TerminalSessionState) => void>();
  private controller: AbortController | null = null;
  private socket: WebSocket | null = null;
  private resources: TerminalResources | null = null;
  private pending: Promise<void> | null = null;

  /** True once this session has reached 'connected' at least once. */
  private everConnected = false;
  /** Last frontmost signal pushed by the renderer. */
  private frontmost = false;
  /**
   * True once this attach() attempt's socket has proven the stream is live
   * (its first data frame arrived), not merely reached onopen — the Hub
   * upgrades the socket before it knows whether the broker stream opened.
   * Reset per attempt.
   */
  private attemptReachedOpen = false;
  /**
   * The current attempt's connect guard: OPEN_TIMEOUT_MS until onopen, then
   * INITIAL_FIRST_FRAME_TIMEOUT_MS (initial connect) or FIRST_FRAME_TIMEOUT_MS
   * (reconnect) until the first data frame.
   */
  private connectGuardTimer: ReturnType<typeof setTimeout> | null = null;
  /**
   * This session owes exactly one automatic reconnect attempt on the next
   * foregrounding. A session property rather than a function of the last
   * disconnectReason/connection combination, so it survives whatever
   * specific cause disarmed it (a retriable WS close, a dead heartbeat, an
   * HTTP 5xx during an attempt, or the agent restarting after being
   * stopped). Cleared on success, on any terminal outcome, and in
   * markUnavailable; a fresh markUnavailable('agent-stopped') requires a
   * new noteAgentAvailable() call to re-arm it.
   */
  private autoArmed = false;
  /**
   * True once this session has independently observed (via noteAgentDown()
   * or a markUnavailable('agent-stopped') call) that the agent's own state
   * is actually down, since the start of the current/last attempt. Gates
   * noteAgentAvailable(): a "running" signal that arrives without this
   * having been set first is a stale snapshot racing an agent-stopped close,
   * not proof of a real down-then-up transition (ptone/scion#2096). Cleared
   * at the start of every attempt (startAttempt), consuming it whether the
   * attempt was automatic or a manual reconnect.
   */
  private agentSeenDown = false;
  /**
   * True after an explicit resume from the terminal pane, authorizing a single
   * automatic connect on the next `noteAgentAvailable()` even when this session
   * has never connected (`!everConnected`). Consumed on the first attempt and
   * cleared by `disarmResumeConnect()`, `markUnavailable()`, or `close()`.
   */
  private resumeConnectArmed = false;
  /** Which trigger started the in-flight/most recent attempt. */
  private currentAttemptManual = true;
  /** The only background timer this session runs: FAILED -> DISCONNECTED after 2 min. */
  private backgroundResetTimer: ReturnType<typeof setTimeout> | null = null;
  /**
   * Pending full-jitter delay before the owed automatic attempt after a
   * 4503 close. While it runs, no automatic attempt starts.
   */
  private reconnectDelayTimer: ReturnType<typeof setTimeout> | null = null;
  /** The `reconnecting` value subscribers saw at the last notification. */
  private notifiedReconnecting = false;

  /** Application heartbeat (liveness only; never drives retries directly). */
  private heartbeatInterval: ReturnType<typeof setInterval> | null = null;
  private heartbeatCheckTimer: ReturnType<typeof setTimeout> | null = null;
  private heartbeatCapable = false;
  private lastInboundAt = 0;

  /** Throttled PTY output activity timestamp tracking. */
  private pendingOutputAt: number | null = null;
  private outputThrottleTimer: ReturnType<typeof setTimeout> | null = null;

  constructor(
    key: string,
    agentId: string,
    private readonly hubUrl: string,
    private readonly initialize: TerminalResourceInitializer,
    private readonly remove: () => void,
    private readonly seedMetadata: (agent: Agent) => void,
    deferConnect = false,
    private readonly random: () => number = Math.random
  ) {
    this.snapshot = {
      key,
      agentId,
      generation: 0,
      connection: deferConnect ? 'idle' : 'loading',
      agent: null,
      error: null,
      disconnectReason: null,
      lastSize: null,
      reconnectFailed: false,
      reconnectFailedManual: false,
      lastOutputAt: null,
    };
  }

  get state(): TerminalSessionState {
    return this.snapshot;
  }

  /**
   * True while an attempt is in flight, and also while the full-jitter wait
   * before the automatic attempt after a 4503 close is running, so the pane
   * shows "Reconnecting..." from the close through the redial.
   */
  get reconnecting(): boolean {
    return this.pending !== null || this.reconnectDelayTimer !== null;
  }

  subscribe(listener: (state: TerminalSessionState) => void): () => void {
    this.listeners.add(listener);
    listener(this.snapshot);
    return () => {
      this.listeners.delete(listener);
    };
  }

  private update(patch: Partial<TerminalSessionState>): void {
    this.snapshot = { ...this.snapshot, ...patch };
    this.notifiedReconnecting = this.reconnecting;
    for (const listener of this.listeners) listener(this.snapshot);
  }

  /**
   * Notifies subscribers when `reconnecting` (which reads `pending` and the
   * jitter timer, not the snapshot) has changed since they were last
   * notified. Connection and disconnect reason only change through
   * update(), which always notifies.
   */
  private notifyIfReconnectingChanged(): void {
    if (this.state.connection === 'closed') return;
    if (this.reconnecting !== this.notifiedReconnecting) this.update({});
  }

  connect(): Promise<void> {
    return this.startAttempt(true);
  }

  /**
   * @param manual true for a user-initiated Reconnect click (or any other
   * external caller); false for an automatic foreground attempt
   * (`maybeAutoAttempt`). Only affects the copy shown on failure — the
   * dedup/attach logic is identical either way.
   */
  private startAttempt(manual: boolean): Promise<void> {
    if (this.pending) return this.pending;
    if (['connected', 'connecting', 'closed'].includes(this.state.connection))
      return Promise.resolve();
    this.controller?.abort();
    this.releaseSocket();
    this.stopHeartbeat();
    this.clearConnectGuard();
    this.clearBackgroundResetTimer();
    this.clearReconnectDelayTimer();
    this.attemptReachedOpen = false;
    // Consume the seen-down observation and any pending resume arm: they
    // authorized at most this one attempt (manual or automatic). A subsequent
    // stale/duplicate "running" signal must not dial again without a fresh
    // down observation.
    this.agentSeenDown = false;
    this.resumeConnectArmed = false;
    this.currentAttemptManual = manual;
    const wasEverConnected = this.everConnected;
    const controller = new AbortController();
    this.controller = controller;
    const generation = this.state.generation + 1;
    // Install the promise before notifying subscribers or invoking consumer code.
    const attempt = Promise.resolve().then(() => this.attach(generation, controller.signal));
    this.pending = attempt;
    // Clear reconnectFailed optimistically: the "Reconnecting..." overlay
    // replaces the prior failure text for the duration of this attempt.
    this.update({
      generation,
      connection: 'loading',
      error: null,
      disconnectReason: null,
      reconnectFailed: false,
      reconnectFailedManual: false,
    });
    void attempt.finally(() => {
      const wasPending = this.pending === attempt;
      if (wasPending) this.pending = null;
      // Attempts that settle synchronously (agent fetch/preflight failure, thrown
      // error, agent-unavailable) never reach a socket, so onclose never fires.
      // Attempts that reach a socket are judged later, by onopen/onclose.
      // Only judge an attempt that was not superseded — markUnavailable()/
      // close()/a newer connect() abort this controller or bump the
      // generation, and an aborted/stale attempt's own settlement must not
      // overwrite whatever state that supersession already set.
      // An attempt that organically discovers the agent is stopped, offline,
      // or otherwise unavailable is also not a "failed reconnect attempt" —
      // it already disarms itself (autoArmed = false) and re-arms only via
      // noteAgentAvailable(), so it must not also set reconnectFailed, which
      // would block that re-arm until a manual click or the 2-min reset.
      // Likewise a preflight that says there is no path to the terminal
      // ('attach-unsupported') is a final answer, shown with the hub's
      // message, not a failed reconnect.
      if (
        !controller.signal.aborted &&
        this.state.generation === generation &&
        wasEverConnected &&
        this.state.disconnectReason !== 'attach-unsupported' &&
        (this.state.connection === 'disconnected' ||
          (this.state.connection === 'unavailable' &&
            !AGENT_UNAVAILABLE_REASONS.has(this.state.disconnectReason)))
      ) {
        this.markReconnectFailed();
      }
      // `reconnecting` reads `pending`, which only just cleared. An attempt
      // that settled without a socket (refused, unavailable, or an error)
      // must tell subscribers, or they stay on "reconnecting". An attempt
      // that handed off to a socket ('connecting') does not: the socket's
      // own events (data, close, error) notify next, and the pane already
      // treats 'connecting' as an attempt, so a repeat notification would
      // only duplicate the 'connecting' state.
      if (wasPending && this.state.connection !== 'connecting') this.notifyIfReconnectingChanged();
    });
    return attempt;
  }

  markUnavailable(reason: 'agent-stopped' | 'agent-deleted', message: string): void {
    if (this.state.connection === 'closed') return;
    // Close existing socket if any — the agent is no longer reachable.
    this.releaseSocket();
    this.stopHeartbeat();
    this.clearConnectGuard();
    this.clearBackgroundResetTimer();
    this.clearReconnectDelayTimer();
    this.controller?.abort();
    // Not armed until a fresh noteAgentAvailable() call re-arms it.
    this.autoArmed = false;
    this.resumeConnectArmed = false;
    // A markUnavailable('agent-stopped') call is itself a direct observation
    // that the agent is down (it is how the SSE bridge reports that), so it
    // satisfies noteAgentAvailable()'s gate the same as an explicit
    // noteAgentDown() call would.
    if (reason === 'agent-stopped') this.agentSeenDown = true;
    this.update({
      connection: 'unavailable',
      error: message,
      disconnectReason: reason,
      reconnectFailed: false,
      reconnectFailedManual: false,
    });
  }

  noteAgentDown(): void {
    if (this.state.connection === 'closed') return;
    this.agentSeenDown = true;
  }

  armResumeConnect(): void {
    if (['closed', 'connected', 'connecting'].includes(this.state.connection)) return;
    this.resumeConnectArmed = true;
    this.agentSeenDown = true;
  }

  disarmResumeConnect(): void {
    this.resumeConnectArmed = false;
  }

  setFrontmost(frontmost: boolean): void {
    if (this.state.connection === 'closed' || this.frontmost === frontmost) return;
    this.frontmost = frontmost;
    if (frontmost) {
      this.clearBackgroundResetTimer();
      // An idle (restored, never-connected) entry connects the first time it
      // becomes frontmost — via selection, placing it in a visible slot, or
      // the tab foregrounding while it is visible. maybeAutoAttempt() would
      // no-op here regardless (everConnected is false for an idle session),
      // so this is a distinct path, not a special case of it.
      if (this.state.connection === 'idle') {
        void this.connect();
        return;
      }
      this.maybeAutoAttempt();
    } else {
      // Navigating away cancels a pending resume-triggered auto-connect so
      // returning later does not unexpectedly dial on a stale resume request.
      this.resumeConnectArmed = false;
      if (this.state.reconnectFailed) {
        this.armBackgroundResetTimer();
      }
    }
  }

  noteAgentAvailable(): void {
    if (
      this.state.connection !== 'unavailable' ||
      !AGENT_UNAVAILABLE_REASONS.has(this.state.disconnectReason)
    )
      return;
    if (!this.everConnected && !this.resumeConnectArmed) return;
    // Require an independent down observation first: see the doc comment on
    // the interface method and on agentSeenDown. Without this, a "running"
    // snapshot that is merely stale relative to an agent-stopped close would
    // dial and fail again at the broker's own open-time check, once per such
    // snapshot (ptone/scion#2096).
    if (!this.agentSeenDown) return;
    this.autoArmed = true;
    this.maybeAutoAttempt();
  }

  /** Runs the single owed attempt, if this session is armed and frontmost. */
  private maybeAutoAttempt(): void {
    if (this.reconnectDelayTimer) return; // the jitter delay calls back when it ends
    if (!this.frontmost || (!this.everConnected && !this.resumeConnectArmed) || this.pending)
      return;
    if (this.state.reconnectFailed || !this.autoArmed) return;
    void this.startAttempt(false);
  }

  /**
   * After a 4503 close: waits a delay drawn uniformly from
   * [0, PROMPT_RECONNECT_MAX_DELAY_MS], then runs the owed attempt (if the
   * pane is still armed and frontmost by then). A manual reconnect, close
   * or markUnavailable cancels the delay.
   */
  private scheduleJitteredAutoAttempt(): void {
    this.clearReconnectDelayTimer();
    const delay = Math.floor(this.random() * (PROMPT_RECONNECT_MAX_DELAY_MS + 1));
    this.reconnectDelayTimer = setTimeout(() => {
      this.reconnectDelayTimer = null;
      this.maybeAutoAttempt();
      // No attempt started (for example a background pane): `reconnecting`
      // is false again.
      this.notifyIfReconnectingChanged();
    }, delay);
    // `reconnecting` is now true.
    this.notifyIfReconnectingChanged();
  }

  private clearReconnectDelayTimer(): void {
    if (this.reconnectDelayTimer) clearTimeout(this.reconnectDelayTimer);
    this.reconnectDelayTimer = null;
  }

  /** An attempt (automatic or manual) failed. Block further auto-attempts. */
  private markReconnectFailed(): void {
    if (this.state.connection === 'closed' || this.state.reconnectFailed) return;
    this.update({ reconnectFailed: true, reconnectFailedManual: this.currentAttemptManual });
    if (!this.frontmost) this.armBackgroundResetTimer();
  }

  /** After 2 minutes in the background, a FAILED pane resets to armed DISCONNECTED. */
  private armBackgroundResetTimer(): void {
    this.clearBackgroundResetTimer();
    this.backgroundResetTimer = setTimeout(() => {
      this.backgroundResetTimer = null;
      if (this.state.connection === 'closed') return;
      if (this.state.reconnectFailed) this.update({ reconnectFailed: false });
    }, BACKGROUND_RESET_MS);
  }

  private clearBackgroundResetTimer(): void {
    if (this.backgroundResetTimer) clearTimeout(this.backgroundResetTimer);
    this.backgroundResetTimer = null;
  }

  private current(generation: number, signal: AbortSignal): boolean {
    return (
      !signal.aborted && this.state.generation === generation && this.state.connection !== 'closed'
    );
  }

  private async attach(generation: number, signal: AbortSignal): Promise<void> {
    const current = (): boolean => this.current(generation, signal);
    try {
      if (!current()) return;
      const endpoint = new URL(`api/v1/agents/${this.state.agentId}`, this.hubUrl).href;
      const response = await apiFetch(endpoint, { signal, authErrors: 'caller' });
      if (!current()) return;
      if (!response.ok) {
        const reason = classifyHttpStatus(response.status);
        const msg = `HTTP ${response.status}: ${response.statusText}`;
        const error = await extractApiError(response, msg);
        if (!current()) return;
        // An HTTP 5xx (or unclassified status) during an attempt is
        // retriable, same as a retriable WS close; 401/403/404 are not.
        this.autoArmed = isRetryableReason(reason);
        this.update({
          connection: 'disconnected',
          disconnectReason: reason,
          error,
        });
        return;
      }
      const agent = (await response.json()) as Agent;
      if (!current()) return;
      if (agent.id?.toLowerCase() !== this.state.agentId)
        throw new Error('Agent metadata does not match the requested UUID.');
      this.seedMetadata(agent);
      this.update({ agent });
      if (!current()) return;
      if (!isTerminalAvailable(agent)) {
        // Not auto-retriable from here: re-arming for a stopped agent goes
        // through markUnavailable/noteAgentAvailable, driven by SSE, not this path.
        this.autoArmed = false;
        // This attempt's own fetch just observed the agent not running/offline
        // firsthand — unlike a WS close reason, this is not a stale signal,
        // so it satisfies noteAgentAvailable()'s down-observation gate too.
        this.agentSeenDown = true;
        this.update({
          connection: 'unavailable',
          disconnectReason: agent.activity === 'offline' ? 'agent-offline' : 'agent-phase',
          error:
            agent.activity === 'offline'
              ? 'Agent is offline. Terminal is not available while the agent is unreachable.'
              : `Agent phase is ${agent.phase}. Terminal is not available until the agent has started.`,
        });
        return;
      }
      // Preflight is authorization only; it cannot prove the broker attach succeeds.
      const preflight = await apiFetch(`${endpoint}/pty`, { signal, authErrors: 'caller' });
      if (!current()) return;
      if (!preflight.ok) {
        const body = await readJsonBody(preflight);
        if (!current()) return;
        // A 503 whose code says the hub has no path to the agent's terminal
        // (the broker's runtime has no attach and the agent has no session
        // serving one) is final: show it, and do not arm a retry. Other
        // 503s keep the retriable server-error handling.
        const noPath =
          preflight.status === 503 && apiErrorCode(body) === ATTACH_UNSUPPORTED_ERROR_CODE;
        const reason = noPath ? 'attach-unsupported' : classifyHttpStatus(preflight.status);
        const message =
          preflight.status === 403
            ? 'You do not have permission to attach to this agent.'
            : preflight.status === 401
              ? 'Authentication required to access this terminal.'
              : preflight.status === 404
                ? 'Agent not found.'
                : (apiErrorMessageFromBody(body) ??
                  (noPath
                    ? NO_PATH_MESSAGE
                    : `Terminal connection failed: ${preflight.statusText}`));
        this.autoArmed = isRetryableReason(reason);
        this.update({ connection: 'disconnected', disconnectReason: reason, error: message });
        return;
      }
      if (!current()) return;
      const reconnect = this.resources !== null;
      if (!this.resources) {
        const initialized = await this.initialize(agent, signal);
        if (!current()) {
          initialized.dispose();
          return;
        }
        this.resources = initialized;
      }
      const resources = this.resources;
      const size = resources.size();
      if (!validSize(size.cols, size.rows))
        throw new Error('Terminal dimensions are not available.');
      const url = new URL(`${endpoint}/pty`);
      url.protocol = url.protocol === 'https:' ? 'wss:' : 'ws:';
      url.searchParams.set('cols', String(size.cols));
      url.searchParams.set('rows', String(size.rows));
      const socket = new WebSocket(url.href);
      this.socket = socket;
      const live = (): boolean => current() && this.socket === socket;
      // onopen only means the Hub upgraded the socket (HTTP 101); it does
      // not mean the broker stream opened. Treating onopen as
      // attempt-succeeded let an accept-then-close sequence (Hub upgrades,
      // then closes with 4503/1011 once OpenStream fails) redial in an
      // unbounded tight loop, wiping resources.reset() on every cycle. The
      // attempt only counts as live once the first data frame confirms it —
      // tmux sends a redraw on attach, so it arrives promptly — with a
      // bounded guard so a silently dead stream cannot hang in
      // "Reconnecting..." forever.
      const confirmAttemptLive = (): void => {
        this.clearConnectGuard();
        this.attemptReachedOpen = true;
        this.everConnected = true;
        this.autoArmed = false;
        this.clearBackgroundResetTimer();
        if (reconnect) resources.reset();
        this.update({
          connection: 'connected',
          error: null,
          disconnectReason: null,
          reconnectFailed: false,
          reconnectFailedManual: false,
        });
        this.startHeartbeat(socket, live);
      };
      // Every attempt, the initial connect included, is bounded twice: by
      // OPEN_TIMEOUT_MS until onopen, then until the first data frame, by
      // INITIAL_FIRST_FRAME_TIMEOUT_MS before the session has ever connected
      // and by FIRST_FRAME_TIMEOUT_MS after. Either one ending leaves
      // 'connecting' for 'disconnected', where the pane offers Retry.
      this.armConnectGuard(socket, live, OPEN_TIMEOUT_MS);
      socket.onopen = (): void => {
        if (!live()) return;
        this.armConnectGuard(
          socket,
          live,
          this.everConnected ? FIRST_FRAME_TIMEOUT_MS : INITIAL_FIRST_FRAME_TIMEOUT_MS
        );
      };
      socket.onmessage = (event: MessageEvent): void => {
        if (!live() || typeof event.data !== 'string') return;
        this.lastInboundAt = Date.now();
        try {
          const message = JSON.parse(event.data) as { type: string; data?: string };
          if (message.type === 'pong') {
            this.heartbeatCapable = true;
            return;
          }
          if (message.type === 'data' && typeof message.data === 'string') {
            if (!this.attemptReachedOpen) confirmAttemptLive();
            resources.write(Uint8Array.from(atob(message.data), (c) => c.charCodeAt(0)));
            if (message.data.length > 0) this.noteOutputActivity(Date.now());
          }
        } catch (error) {
          console.warn('[Terminal] Failed to parse WebSocket message:', error);
        }
      };
      socket.onclose = (event: CloseEvent): void => {
        if (!live()) return;
        this.socket = null;
        this.stopHeartbeat();
        this.clearConnectGuard();
        const reason = closeReasonFor(event.code, event.reason);
        // If this attempt's socket never proved live and we had connected
        // before, this was itself a failed reconnect attempt, not a fresh
        // disconnect.
        const wasFailedAttempt =
          reason === 'network' && !this.attemptReachedOpen && this.everConnected;
        // Only 'network' (a retriable close code) arms a further attempt; a
        // terminal or detached code clears it, same as any other terminal outcome.
        this.autoArmed = reason === 'network';
        // agent-stopped is unavailable-because-of-the-agent, same as the SSE
        // markUnavailable path, so it surfaces the same connection state and
        // copy and re-arms the same way, via noteAgentAvailable() only.
        //
        // Deliberately does NOT set agentSeenDown here: the broker's own
        // check that produced this close is authoritative about the agent
        // being down right now, but SSE's independently-polled view of the
        // agent can still be lagging behind it. Trusting this close alone as
        // "seen down" would let a metadata snapshot that has not caught up
        // yet — still reporting the pre-crash 'running' phase — satisfy
        // noteAgentAvailable()'s gate immediately, reintroducing the stale
        // "running" dial loop this gate exists to prevent. agentSeenDown is
        // set only by an independent SSE observation (noteAgentDown() or
        // markUnavailable('agent-stopped')), via the workspace-root bridge.
        const agentStopped = reason === 'agent-stopped';
        this.update({
          connection: agentStopped ? 'unavailable' : 'disconnected',
          disconnectReason: reason,
          error: agentStopped
            ? AGENT_STOPPED_MESSAGE
            : reason === 'detached'
              ? null
              : `Connection closed (code: ${event.code})`,
        });
        if (reason === 'network') {
          if (wasFailedAttempt) this.markReconnectFailed();
          else if (event.code === PTY_CLOSE.UPSTREAM_UNAVAILABLE)
            this.scheduleJitteredAutoAttempt();
          else this.maybeAutoAttempt();
        }
      };
      socket.onerror = (): void => {
        // Rule: classify in onclose only (fixes the onerror-before-onclose bug).
        // Browsers always fire close after error; this is a defensive fallback
        // for the rare case onclose never arrives.
        if (!live()) return;
        setTimeout(() => {
          if (!live() || this.socket !== socket) return;
          this.socket = null;
          this.stopHeartbeat();
          this.clearConnectGuard();
          try {
            socket.close();
          } catch {
            /* best effort */
          }
          // Mirrors onclose's own wasFailedAttempt/autoArmed handling: this
          // fallback only fires when close never arrived, so it needs the
          // same "was this a failed reconnect attempt" judgment.
          const wasFailedAttempt = !this.attemptReachedOpen && this.everConnected;
          this.autoArmed = true;
          this.update({
            connection: 'disconnected',
            disconnectReason: 'connect-error',
            error: 'WebSocket connection error',
          });
          if (wasFailedAttempt) this.markReconnectFailed();
          else this.maybeAutoAttempt();
        }, CONNECT_ERROR_FALLBACK_MS);
      };
      this.update({ connection: 'connecting', lastSize: size });
    } catch (error) {
      if (current()) {
        this.autoArmed = true; // fetch/setup threw (e.g. a network TypeError): retriable
        this.update({
          connection: 'disconnected',
          disconnectReason: 'network',
          error: error instanceof Error ? error.message : 'Failed to connect to terminal',
        });
      }
    }
  }

  /** Detects a dead peer even when no close frame ever arrives. */
  private startHeartbeat(socket: WebSocket, live: () => boolean): void {
    this.stopHeartbeat();
    this.heartbeatCapable = false;
    this.lastInboundAt = Date.now();
    this.heartbeatInterval = setInterval(() => {
      if (!live() || this.socket !== socket) {
        this.stopHeartbeat();
        return;
      }
      const sentAt = Date.now();
      try {
        socket.send(JSON.stringify({ type: 'ping', timestamp: sentAt }));
      } catch {
        return;
      }
      if (this.heartbeatCheckTimer) clearTimeout(this.heartbeatCheckTimer);
      this.heartbeatCheckTimer = setTimeout(() => {
        if (!live() || this.socket !== socket) return;
        // Capability detection: only enforce the timeout once a pong has ever
        // arrived on this socket. Against an old Hub, the heartbeat is inert.
        if (this.heartbeatCapable && this.lastInboundAt < sentAt) {
          this.handleDeadSocket(socket);
        }
      }, HEARTBEAT_TIMEOUT_MS);
    }, HEARTBEAT_INTERVAL_MS);
  }

  private stopHeartbeat(): void {
    if (this.heartbeatInterval) clearInterval(this.heartbeatInterval);
    if (this.heartbeatCheckTimer) clearTimeout(this.heartbeatCheckTimer);
    this.heartbeatInterval = null;
    this.heartbeatCheckTimer = null;
  }

  /** (Re)starts the bounded wait for the attempt's next connect step. */
  private armConnectGuard(socket: WebSocket, live: () => boolean, timeoutMs: number): void {
    this.clearConnectGuard();
    this.connectGuardTimer = setTimeout(() => {
      this.connectGuardTimer = null;
      if (!live() || this.socket !== socket) return;
      this.handleConnectTimeout(socket);
    }, timeoutMs);
  }

  private clearConnectGuard(): void {
    if (this.connectGuardTimer) clearTimeout(this.connectGuardTimer);
    this.connectGuardTimer = null;
  }

  /**
   * The socket did not open, or opened but sent no data, within its guard
   * window: end the attempt instead of hanging in 'connecting' forever, and
   * instead of silently redialing forever. The socket is closed with its
   * handlers detached first, so a late open, message or close cannot change
   * the state afterward.
   */
  private handleConnectTimeout(socket: WebSocket): void {
    if (this.socket !== socket) return;
    this.socket = null;
    this.stopHeartbeat();
    try {
      socket.onopen = null;
      socket.onclose = null;
      socket.onerror = null;
      socket.onmessage = null;
      socket.close();
    } catch {
      /* best effort */
    }
    this.autoArmed = true;
    this.update({
      connection: 'disconnected',
      disconnectReason: 'network',
      error: 'No response from the terminal stream.',
    });
    // attemptReachedOpen is still false here (the first data frame clears
    // the guard before it can fire), so this attempt never produced data. A
    // reconnect that times out is a failed attempt, same as onclose's
    // wasFailedAttempt. An initial connect is not a reconnect: it stays in
    // plain 'disconnected', as an initial connect closed by the network does.
    if (this.everConnected) this.markReconnectFailed();
  }

  /** No response to ping: go straight to disconnected without waiting for onclose. */
  private handleDeadSocket(socket: WebSocket): void {
    this.stopHeartbeat();
    this.clearConnectGuard();
    if (this.socket !== socket) return;
    this.socket = null;
    try {
      socket.onopen = null;
      socket.onclose = null;
      socket.onerror = null;
      socket.onmessage = null;
      socket.close();
    } catch {
      /* best effort */
    }
    // The heartbeat only runs once connected, so everConnected is already true.
    this.autoArmed = true;
    this.update({
      connection: 'disconnected',
      disconnectReason: 'network',
      error: 'Connection appears to be lost (no response to ping).',
    });
    this.maybeAutoAttempt();
  }

  sendData(data: string): boolean {
    if (this.state.connection !== 'connected' || this.socket?.readyState !== WebSocket.OPEN)
      return false;
    const bytes = new TextEncoder().encode(data);
    // Avoid spreading arbitrarily long paste input onto the JavaScript stack.
    let binary = '';
    for (const byte of bytes) binary += String.fromCharCode(byte);
    this.socket.send(JSON.stringify({ type: 'data', data: btoa(binary) }));
    return true;
  }

  resize(cols: number, rows: number): void {
    if (
      !validSize(cols, rows) ||
      this.state.connection !== 'connected' ||
      this.socket?.readyState !== WebSocket.OPEN
    )
      return;
    this.socket.send(JSON.stringify({ type: 'resize', cols, rows }));
    this.update({ lastSize: { cols, rows } });
  }

  close(reason: 'explicit' | 'navigation' = 'explicit'): void {
    if (this.state.connection === 'closed') return;
    // Cleanup is exhaustive even if a renderer or subscriber throws. Removal
    // must still release the aggregate subscription for the last session.
    const errors: unknown[] = [];
    const attempt = (cleanup: () => void): void => {
      try {
        cleanup();
      } catch (error) {
        errors.push(error);
      }
    };
    if (reason === 'explicit')
      attempt(() => {
        this.sendData('\x02d');
      });
    this.controller?.abort();
    this.resumeConnectArmed = false;
    attempt(() => this.stopHeartbeat());
    attempt(() => this.clearConnectGuard());
    attempt(() => this.clearBackgroundResetTimer());
    attempt(() => this.clearReconnectDelayTimer());
    attempt(() => this.clearOutputThrottleTimer());
    attempt(() => this.releaseSocket());
    attempt(() => this.releaseResources());
    attempt(() => this.remove());
    attempt(() =>
      this.update({
        generation: this.state.generation + 1,
        connection: 'closed',
        disconnectReason: null,
      })
    );
    this.listeners.clear();
    if (errors.length) throw new AggregateError(errors, 'Terminal session disposal failed.');
  }

  private releaseSocket(): void {
    const socket = this.socket;
    this.socket = null;
    if (socket) socket.close(1000, 'detach');
  }

  private releaseResources(): void {
    const resources = this.resources;
    this.resources = null;
    resources?.dispose();
  }

  private clearOutputThrottleTimer(): void {
    if (this.outputThrottleTimer !== null) {
      clearTimeout(this.outputThrottleTimer);
      this.outputThrottleTimer = null;
    }
    this.pendingOutputAt = null;
  }

  private noteOutputActivity(now: number): void {
    if (this.state.connection === 'closed') return;
    const last = this.snapshot.lastOutputAt;
    if (last === null || now - last >= OUTPUT_ACTIVITY_THROTTLE_MS) {
      this.clearOutputThrottleTimer();
      this.update({ lastOutputAt: now });
      return;
    }
    this.pendingOutputAt = now;
    if (this.outputThrottleTimer !== null) return;
    const delay = Math.max(0, OUTPUT_ACTIVITY_THROTTLE_MS - (now - last));
    this.outputThrottleTimer = setTimeout(() => {
      this.outputThrottleTimer = null;
      const pending = this.pendingOutputAt;
      this.pendingOutputAt = null;
      if (pending !== null && this.state.connection !== 'closed') {
        this.update({ lastOutputAt: pending });
      }
    }, delay);
  }
}

/**
 * Maps a PTY WebSocket close code (and, for 4410, its close-frame reason
 * string) to a disconnect reason. A 4410 closed because the runtime reports
 * the agent's container stopped or crashed (reason agent_stopped) becomes
 * 'agent-stopped', which AGENT_UNAVAILABLE_REASONS re-arms once the agent is
 * confirmed running again (ptone/scion#2096); a plain 4410 (session_ended,
 * container_removed, an empty string, or an undefined/missing reason — the
 * real CloseEvent.reason is always a string, but this stays permissive for
 * test doubles and non-standard runtimes) stays 'session-ended', with no
 * auto attempt ever.
 */
function closeReasonFor(code: number, reason: string | undefined): TerminalDisconnectReason {
  const disposition = classifyPtyClose(code);
  if (disposition === 'detached') return 'detached';
  if (disposition === 'terminal') {
    switch (code) {
      case PTY_CLOSE.AUTH_REQUIRED:
        return 'auth-401';
      case PTY_CLOSE.FORBIDDEN:
        return 'auth-403';
      case PTY_CLOSE.AGENT_NOT_FOUND:
        return 'not-found';
      case PTY_CLOSE.SESSION_GONE:
        return reason === AGENT_STOPPED_CLOSE_REASON ? 'agent-stopped' : 'session-ended';
      default:
        // Unknown application code: fail safe, same as the Go/TS classifiers.
        return 'server-error';
    }
  }
  return 'network';
}

/** Parses a response body as JSON, or undefined when it is not JSON. */
async function readJsonBody(res: Response): Promise<unknown> {
  try {
    return await res.json();
  } catch {
    return undefined;
  }
}

/** The machine-readable error.code of a hub API error body, if any. */
function apiErrorCode(body: unknown): string | undefined {
  if (body === null || typeof body !== 'object') return undefined;
  const error = (body as { error?: unknown }).error;
  if (error === null || typeof error !== 'object') return undefined;
  const code = (error as { code?: unknown }).code;
  return typeof code === 'string' ? code : undefined;
}

/** Whether an HTTP-classified disconnect reason is retriable. */
function isRetryableReason(reason: TerminalDisconnectReason): boolean {
  return reason === 'server-error';
}

function classifyHttpStatus(status: number): TerminalDisconnectReason {
  if (status === 401) return 'auth-401';
  if (status === 403) return 'auth-403';
  if (status === 404) return 'not-found';
  if (status >= 500) return 'server-error';
  return 'server-error'; // unclassified HTTP errors are server-side, not network
}

function validSize(cols: number, rows: number): boolean {
  return Number.isInteger(cols) && Number.isInteger(rows) && cols > 0 && rows > 0;
}
