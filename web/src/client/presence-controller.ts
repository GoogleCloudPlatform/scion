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
 * App-wide coarse user presence controller.
 *
 * Tracks local browser activity across all SPA shells using passive DOM
 * interaction listeners (storing only a monotonic timestamp — never key
 * values, coordinates, DOM targets, or URLs), merges same-account tabs within
 * a browser profile via BroadcastChannel('scion:presence'), elects a single
 * heartbeat leader tab, and sends coarse 'active' / 'away' leases to the Hub.
 *
 * Also exposes a passive, read-only local-browser presence hook
 * (`getLocalPresenceState` / `onLocalPresenceChange`) for optional consumers.
 * Reading or subscribing never starts tracking, never registers DOM listeners,
 * and never reflects cross-device aggregate state from other devices.
 */

import type { PresenceVisibility } from '../shared/types.js';
import { ACCOUNT_TEARDOWN_EVENT, setActivePresenceClientId } from '../utils/auth.js';
import { apiFetch } from './api.js';
import { browserPath } from './navigation.js';
import { ResumeRefresh } from './resume-refresh.js';
import { getSSEBrowserId, getSSETabId } from './sse-client.js';
import { stateManager } from './state.js';

/** Coarse local-browser presence state exposed to optional local consumers. */
export type LocalPresenceState = 'active' | 'away' | 'disabled' | 'unknown';

/** Coarse states reported to POST /api/v1/presence. */
export type ReportedPresenceState = 'active' | 'away';

/** Teardown reasons passed by main.ts lifecycle hooks. */
export type PresenceTeardownReason = 'account_teardown' | 'unload';

/** Window event dispatched by Profile Settings when presence visibility changes. */
export const PRESENCE_VISIBILITY_CHANGED_EVENT = 'scion:presence-visibility-changed';

/** BroadcastChannel name for same-account tab merging. */
export const PRESENCE_CHANNEL_NAME = 'scion:presence';

/** Focused visible-tab idle timeout (5 minutes). */
export const IDLE_TIMEOUT_MS = 5 * 60 * 1000;

/** Hidden-tab grace window before transitioning active -> away (15 seconds). */
export const HIDDEN_GRACE_MS = 15 * 1000;

/** Minimum interval between sampled pointermove interactions (10 seconds). */
export const POINTERMOVE_THROTTLE_MS = 10 * 1000;

/** Steady-state heartbeat interval while active (60 seconds +/- 10%). */
export const ACTIVE_HEARTBEAT_MS = 60 * 1000;

/** Steady-state heartbeat interval while away (120 seconds +/- 10%). */
export const AWAY_HEARTBEAT_MS = 120 * 1000;

/** Proportional jitter applied to heartbeat intervals (+/- 10%). */
export const HEARTBEAT_JITTER_RATIO = 0.1;

/** Max age before a silent peer tab entry is pruned as stale (3 minutes). */
export const TAB_STALE_MS = 180 * 1000;

export interface PresenceVisibilityChangedDetail {
  readonly visibility: PresenceVisibility;
}

/** Minimal BroadcastChannel surface used by PresenceController (test seam). */
export interface PresenceBroadcastChannel {
  postMessage(message: unknown): void;
  close(): void;
  addEventListener(type: 'message', listener: (event: MessageEvent) => void): void;
  removeEventListener(type: 'message', listener: (event: MessageEvent) => void): void;
}

/** Minimal SSE connection-event source (test seam; defaults to stateManager). */
export interface PresenceConnectionSource {
  addEventListener(type: 'connected' | 'disconnected', listener: EventListener): void;
  removeEventListener(type: 'connected' | 'disconnected', listener: EventListener): void;
}

export interface PresenceControllerOptions {
  /** Current signed-in user ID (scopes BroadcastChannel messages to one account). */
  accountId: string;
  /** Initial presence visibility preference if already known from /auth/me. */
  initialVisibility?: PresenceVisibility | undefined;
  /** Override clientId (defaults to scion:sse:browser-id with BroadcastChannel, else tab-id). */
  clientId?: string;
  /** Override per-tab ID (defaults to scion:sse:tab-id). */
  tabId?: string;
  /** Override visible-tab idle timeout (ms). */
  idleTimeoutMs?: number;
  /** Override hidden-tab grace period (ms). */
  hiddenGraceMs?: number;
  /** Override pointermove throttle interval (ms). */
  pointermoveThrottleMs?: number;
  /** Override active heartbeat interval (ms). */
  activeHeartbeatMs?: number;
  /** Override away heartbeat interval (ms). */
  awayHeartbeatMs?: number;
  /** Override peer tab staleness timeout (ms). */
  tabStaleMs?: number;
  /** Random source in [0, 1) for heartbeat jitter. Defaults to Math.random. */
  random?: () => number;
  /** Monotonic clock (ms). Defaults to () => performance.now(). */
  perfNow?: () => number;
  /** Wall clock (ms) for BroadcastChannel peer timestamps. Defaults to Date.now. */
  wallNow?: () => number;
  /** Injectable Document (test seam). */
  doc?: Document;
  /** Injectable Window (test seam). */
  win?: Window;
  /** Injectable BroadcastChannel factory; return null to exercise tab-local fallback. */
  createBroadcastChannel?: (name: string) => PresenceBroadcastChannel | null;
  /** Injectable SSE connection event source (defaults to stateManager). */
  connectionSource?: PresenceConnectionSource | null;
  /** Injectable fetch for POST /api/v1/presence (defaults to apiFetch). */
  upsertFetch?: (path: string, init: RequestInit) => Promise<Response>;
  /** Injectable fetch for POST /api/v1/presence/offline keepalive send. */
  offlineFetch?: (path: string, init: RequestInit) => Promise<Response>;
}

type PresenceChannelMessage =
  | {
      type: 'state';
      accountId: string;
      tabId: string;
      state: ReportedPresenceState;
      ts: number;
    }
  | {
      type: 'poll';
      accountId: string;
      tabId: string;
      ts: number;
    }
  | {
      type: 'tab-closed';
      accountId: string;
      tabId: string;
    }
  | {
      type: 'logout';
      accountId: string;
      tabId: string;
    }
  | {
      type: 'visibility-changed';
      accountId: string;
      tabId: string;
      visibility: PresenceVisibility;
    };

interface PeerTabEntry {
  state: ReportedPresenceState;
  ts: number;
}

const IMMEDIATE_INTERACTION_EVENTS = ['pointerdown', 'keydown', 'wheel', 'touchstart'] as const;

function defaultCreateBroadcastChannel(name: string): PresenceBroadcastChannel | null {
  if (typeof BroadcastChannel === 'undefined') return null;
  try {
    return new BroadcastChannel(name);
  } catch {
    return null;
  }
}

function defaultUpsertFetch(path: string, init: RequestInit): Promise<Response> {
  return apiFetch(path, { ...init, authErrors: 'caller' });
}

function defaultOfflineFetch(path: string, init: RequestInit): Promise<Response> {
  // Direct fetch with keepalive: true so unload offline sends bypass apiFetch's
  // 401/403 redirect/toast handling while preserving credentials and JSON CSRF headers.
  // eslint-disable-next-line no-restricted-globals -- unload keepalive send must not trigger global redirects/toasts
  return fetch(path, init);
}

/**
 * Coordinates local browser activity tracking, same-account tab merging,
 * leader-elected heartbeats, and local-browser state notifications.
 */
export class PresenceController {
  private readonly accountId: string;
  private readonly tabId: string;
  private readonly idleTimeoutMs: number;
  private readonly hiddenGraceMs: number;
  private readonly pointermoveThrottleMs: number;
  private readonly activeHeartbeatMs: number;
  private readonly awayHeartbeatMs: number;
  private readonly tabStaleMs: number;
  private readonly random: () => number;
  private readonly perfNow: () => number;
  private readonly wallNow: () => number;
  private readonly doc: Document;
  private readonly win: Window;
  private readonly createBroadcastChannel: (name: string) => PresenceBroadcastChannel | null;
  private readonly connectionSource: PresenceConnectionSource | null;
  private readonly upsertFetch: (path: string, init: RequestInit) => Promise<Response>;
  private readonly offlineFetch: (path: string, init: RequestInit) => Promise<Response>;
  private readonly explicitClientId: string | undefined;

  private clientId = '';
  private channel: PresenceBroadcastChannel | null = null;
  private resumeRefresh: ResumeRefresh | null = null;
  private readonly peerTabs = new Map<string, PeerTabEntry>();
  private readonly subscribers = new Set<(state: LocalPresenceState) => void>();

  private running = false;
  private tornDown = false;
  private disabled = false;
  private disconnected = false;
  private offlineSent = false;

  private ownTabState: ReportedPresenceState = 'away';
  private localState: LocalPresenceState = 'unknown';
  private lastInteractionAt = 0;
  private lastPointermoveAt = -Infinity;
  private lastSentState: ReportedPresenceState | null = null;

  private idleTimer: ReturnType<typeof setTimeout> | null = null;
  private hiddenGraceTimer: ReturnType<typeof setTimeout> | null = null;
  private heartbeatTimer: ReturnType<typeof setTimeout> | null = null;

  private onLocalStateChangeHook: ((state: LocalPresenceState) => void) | null = null;

  constructor(options: PresenceControllerOptions) {
    this.accountId = options.accountId;
    this.explicitClientId = options.clientId;
    this.tabId = options.tabId ?? getSSETabId();
    this.idleTimeoutMs = options.idleTimeoutMs ?? IDLE_TIMEOUT_MS;
    this.hiddenGraceMs = options.hiddenGraceMs ?? HIDDEN_GRACE_MS;
    this.pointermoveThrottleMs = options.pointermoveThrottleMs ?? POINTERMOVE_THROTTLE_MS;
    this.activeHeartbeatMs = options.activeHeartbeatMs ?? ACTIVE_HEARTBEAT_MS;
    this.awayHeartbeatMs = options.awayHeartbeatMs ?? AWAY_HEARTBEAT_MS;
    this.tabStaleMs = options.tabStaleMs ?? TAB_STALE_MS;
    this.random = options.random ?? ((): number => Math.random());
    this.perfNow = options.perfNow ?? ((): number => performance.now());
    this.wallNow = options.wallNow ?? Date.now;
    this.doc = options.doc ?? document;
    this.win = options.win ?? window;
    this.createBroadcastChannel = options.createBroadcastChannel ?? defaultCreateBroadcastChannel;
    this.connectionSource =
      options.connectionSource === undefined ? stateManager : options.connectionSource;
    this.upsertFetch = options.upsertFetch ?? defaultUpsertFetch;
    this.offlineFetch = options.offlineFetch ?? defaultOfflineFetch;
    this.disabled = options.initialVisibility === 'hidden';
  }

  /** Returns the active presence clientId (browser ID or tab-local fallback). */
  getClientId(): string {
    return this.clientId;
  }

  /** Returns this tab's current local-browser presence state (never cross-device aggregate). */
  getLocalState(): LocalPresenceState {
    return this.localState;
  }

  /** Subscribes to local-browser presence state changes on this controller instance. */
  onLocalStateChange(cb: (state: LocalPresenceState) => void): () => void {
    this.subscribers.add(cb);
    return () => {
      this.subscribers.delete(cb);
    };
  }

  /** Internal hook used by the module-level singleton wrapper. */
  setSingletonListener(cb: ((state: LocalPresenceState) => void) | null): void {
    this.onLocalStateChangeHook = cb;
  }

  /** Starts tracking local interaction, tab merging, and heartbeats. */
  start(): void {
    if (this.running || this.tornDown) return;
    this.running = true;
    this.offlineSent = false;

    this.channel = this.createBroadcastChannel(PRESENCE_CHANNEL_NAME);
    this.clientId = this.explicitClientId ?? (this.channel ? getSSEBrowserId() : this.tabId);
    setActivePresenceClientId(this.clientId);

    if (this.channel) {
      this.channel.addEventListener('message', this.onChannelMessage);
    }

    for (const evt of IMMEDIATE_INTERACTION_EVENTS) {
      this.win.addEventListener(evt, this.onInteraction, { passive: true });
    }
    this.win.addEventListener('pointermove', this.onPointermove, { passive: true });
    this.doc.addEventListener('visibilitychange', this.onVisibilityChange);
    this.win.addEventListener('online', this.onOnline);
    this.win.addEventListener('offline', this.onOffline);
    this.win.addEventListener('pagehide', this.onPageHide);
    this.win.addEventListener(ACCOUNT_TEARDOWN_EVENT, this.onAccountTeardownEvent);
    this.win.addEventListener(
      PRESENCE_VISIBILITY_CHANGED_EVENT,
      this.onVisibilityPreferenceChanged
    );

    this.resumeRefresh = new ResumeRefresh(() => this.resync(), {
      now: this.wallNow,
      doc: this.doc,
      win: this.win,
    });
    this.resumeRefresh.start();

    if (this.connectionSource) {
      this.connectionSource.addEventListener('connected', this.onSSEConnected);
      this.connectionSource.addEventListener('disconnected', this.onSSEDisconnected);
    }

    this.disconnected = typeof navigator !== 'undefined' && navigator.onLine === false;

    if (this.doc.visibilityState === 'visible') {
      this.lastInteractionAt = this.perfNow();
      this.ownTabState = 'active';
      this.armIdleTimer(this.idleTimeoutMs);
    } else {
      this.ownTabState = 'away';
    }

    if (this.disabled) {
      this.updateLocalState('disabled');
      return;
    }

    this.broadcast({
      type: 'poll',
      accountId: this.accountId,
      tabId: this.tabId,
      ts: this.wallNow(),
    });
    this.broadcastOwnState();

    this.recomputeAndSync({ forceSend: true });
  }

  /** Stops all timers, listeners, and BroadcastChannel without sending offline. */
  stop(): void {
    if (!this.running) return;
    this.running = false;
    this.clearTimers();

    for (const evt of IMMEDIATE_INTERACTION_EVENTS) {
      this.win.removeEventListener(evt, this.onInteraction);
    }
    this.win.removeEventListener('pointermove', this.onPointermove);
    this.doc.removeEventListener('visibilitychange', this.onVisibilityChange);
    this.win.removeEventListener('online', this.onOnline);
    this.win.removeEventListener('offline', this.onOffline);
    this.win.removeEventListener('pagehide', this.onPageHide);
    this.win.removeEventListener(ACCOUNT_TEARDOWN_EVENT, this.onAccountTeardownEvent);
    this.win.removeEventListener(
      PRESENCE_VISIBILITY_CHANGED_EVENT,
      this.onVisibilityPreferenceChanged
    );

    this.resumeRefresh?.stop();
    this.resumeRefresh = null;

    if (this.connectionSource) {
      this.connectionSource.removeEventListener('connected', this.onSSEConnected);
      this.connectionSource.removeEventListener('disconnected', this.onSSEDisconnected);
    }

    if (this.channel) {
      this.channel.removeEventListener('message', this.onChannelMessage);
      try {
        this.channel.close();
      } catch {
        // Ignore channel close errors on teardown.
      }
      this.channel = null;
    }

    this.peerTabs.clear();
    this.lastSentState = null;
    setActivePresenceClientId(null);
  }

  /** Tears down the controller on account teardown or page unload. */
  teardown(reason: PresenceTeardownReason): void {
    if (reason === 'account_teardown') {
      if (this.tornDown) return;
      this.tornDown = true;
      this.win.removeEventListener('pageshow', this.onPageShow);
      if (this.running) {
        this.broadcast({
          type: 'logout',
          accountId: this.accountId,
          tabId: this.tabId,
        });
      }
      this.stop();
      this.updateLocalState('unknown');
      return;
    }

    this.handlePageHide(false);
  }

  private handlePageHide(persisted: boolean): void {
    if (!this.running || this.offlineSent) return;
    this.offlineSent = true;
    this.pruneStalePeers();
    const hasLivePeers = this.peerTabs.size > 0;
    this.broadcast({
      type: 'tab-closed',
      accountId: this.accountId,
      tabId: this.tabId,
    });
    const shouldSendOffline = !hasLivePeers && !this.disabled && !this.tornDown && !!this.clientId;
    const clientIdToClear = this.clientId;
    this.stop();
    this.updateLocalState('unknown');

    if (persisted && !this.tornDown) {
      this.win.addEventListener('pageshow', this.onPageShow);
    }

    if (shouldSendOffline) {
      try {
        void this.offlineFetch(browserPath('/api/v1/presence/offline'), {
          method: 'POST',
          keepalive: true,
          credentials: 'include',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ clientId: clientIdToClear }),
        }).catch(() => undefined);
      } catch {
        // Best-effort unload signal.
      }
    }
  }

  /** Forces an immediate local state recomputation and server upsert if leader. */
  resync(): void {
    if (!this.running || this.tornDown || this.disabled) return;
    this.disconnected = false;
    this.recomputeOwnTabState();
    this.broadcastOwnState();
    this.recomputeAndSync({ forceSend: true });
  }

  private readonly onInteraction = (): void => {
    if (!this.running || this.tornDown || this.disabled) return;
    if (this.doc.visibilityState !== 'visible') return;
    this.recordLocalInteraction();
  };

  private readonly onPointermove = (): void => {
    if (!this.running || this.tornDown || this.disabled) return;
    if (this.doc.visibilityState !== 'visible') return;
    const now = this.perfNow();
    if (now - this.lastPointermoveAt < this.pointermoveThrottleMs) return;
    this.lastPointermoveAt = now;
    this.recordLocalInteraction(now);
  };

  private recordLocalInteraction(now = this.perfNow()): void {
    this.lastInteractionAt = now;
    this.clearHiddenGraceTimer();
    this.armIdleTimer(this.idleTimeoutMs);
    if (this.ownTabState !== 'active') {
      this.ownTabState = 'active';
      this.broadcastOwnState();
      this.recomputeAndSync({ forceSend: false });
    }
  }

  private readonly onVisibilityChange = (): void => {
    if (!this.running || this.tornDown || this.disabled) return;
    if (this.doc.visibilityState === 'hidden') {
      this.clearIdleTimer();
      if (this.ownTabState === 'active' && this.hiddenGraceTimer === null) {
        this.hiddenGraceTimer = setTimeout(() => {
          this.hiddenGraceTimer = null;
          if (!this.running || this.tornDown || this.disabled) return;
          if (this.doc.visibilityState !== 'hidden') return;
          if (this.ownTabState !== 'away') {
            this.ownTabState = 'away';
            this.broadcastOwnState();
            this.recomputeAndSync({ forceSend: false });
          }
        }, this.hiddenGraceMs);
      }
      return;
    }

    if (this.doc.visibilityState === 'visible') {
      this.clearHiddenGraceTimer();
      const prev = this.ownTabState;
      this.recomputeOwnTabState();
      if (this.ownTabState !== prev) {
        this.broadcastOwnState();
        this.recomputeAndSync({ forceSend: false });
      }
    }
  };

  private recomputeOwnTabState(): void {
    if (this.doc.visibilityState !== 'visible') {
      this.clearIdleTimer();
      return;
    }
    const elapsed = this.perfNow() - this.lastInteractionAt;
    if (elapsed < this.idleTimeoutMs) {
      this.ownTabState = 'active';
      this.armIdleTimer(this.idleTimeoutMs - elapsed);
    } else {
      this.ownTabState = 'away';
      this.clearIdleTimer();
    }
  }

  private readonly onOnline = (): void => {
    if (!this.running || this.tornDown || this.disabled) return;
    this.resync();
  };

  private readonly onOffline = (): void => {
    if (!this.running || this.tornDown) return;
    this.disconnected = true;
    this.clearHeartbeatTimer();
    if (!this.disabled) {
      this.updateLocalState('unknown');
    }
  };

  private readonly onSSEConnected = (): void => {
    if (!this.running || this.tornDown || this.disabled) return;
    this.resync();
  };

  private readonly onSSEDisconnected = (): void => {
    if (!this.running || this.tornDown) return;
    this.disconnected = true;
    if (!this.disabled) {
      this.updateLocalState('unknown');
    }
  };

  private readonly onPageHide = (event: Event): void => {
    const persisted = (event as PageTransitionEvent).persisted === true;
    this.handlePageHide(persisted);
  };

  private readonly onPageShow = (event: Event): void => {
    if ((event as PageTransitionEvent).persisted !== true) return;
    this.win.removeEventListener('pageshow', this.onPageShow);
    if (this.tornDown || this.running) return;
    this.start();
  };

  private readonly onAccountTeardownEvent = (): void => {
    this.teardown('account_teardown');
  };

  private readonly onVisibilityPreferenceChanged = (event: Event): void => {
    if (!this.running || this.tornDown) return;
    const visibility = (event as CustomEvent<PresenceVisibilityChangedDetail>).detail?.visibility;
    if (
      visibility !== 'shared_projects' &&
      visibility !== 'users_only' &&
      visibility !== 'hidden'
    ) {
      return;
    }
    this.applyVisibilityPreference(visibility, true);
  };

  private applyVisibilityPreference(
    visibility: PresenceVisibility,
    shouldBroadcast: boolean
  ): void {
    if (shouldBroadcast) {
      this.broadcast({
        type: 'visibility-changed',
        accountId: this.accountId,
        tabId: this.tabId,
        visibility,
      });
    }

    if (visibility === 'hidden') {
      this.disabled = true;
      this.clearTimers();
      this.lastSentState = null;
      this.updateLocalState('disabled');
      return;
    }

    // Re-enabled from 'hidden' -> 'shared_projects' or 'users_only'.
    const wasDisabled = this.disabled;
    this.disabled = false;
    if (wasDisabled) {
      if (this.doc.visibilityState === 'visible') {
        this.lastInteractionAt = this.perfNow();
        this.ownTabState = 'active';
        this.armIdleTimer(this.idleTimeoutMs);
      } else {
        this.ownTabState = 'away';
      }
      this.broadcast({
        type: 'poll',
        accountId: this.accountId,
        tabId: this.tabId,
        ts: this.wallNow(),
      });
      this.broadcastOwnState();
      this.recomputeAndSync({ forceSend: true });
    }
  }

  private readonly onChannelMessage = (event: MessageEvent): void => {
    if (!this.running || this.tornDown) return;
    const msg = event.data as PresenceChannelMessage | null | undefined;
    if (!msg || typeof msg !== 'object') return;
    if (msg.accountId !== this.accountId || msg.tabId === this.tabId) return;

    switch (msg.type) {
      case 'logout':
        this.tornDown = true;
        this.stop();
        this.updateLocalState('unknown');
        return;

      case 'visibility-changed':
        this.applyVisibilityPreference(msg.visibility, false);
        return;

      case 'poll':
        if (!this.disabled) {
          this.broadcastOwnState();
        }
        return;

      case 'state':
        this.peerTabs.set(msg.tabId, { state: msg.state, ts: msg.ts });
        if (!this.disabled) {
          this.recomputeAndSync({ forceSend: false });
        }
        return;

      case 'tab-closed': {
        const wasLeader = this.isLeader();
        this.peerTabs.delete(msg.tabId);
        if (!this.disabled) {
          const becameLeader = !wasLeader && this.isLeader();
          this.recomputeAndSync({ forceSend: becameLeader });
        }
        return;
      }
    }
  };

  private pruneStalePeers(): void {
    const cutoff = this.wallNow() - this.tabStaleMs;
    for (const [id, entry] of this.peerTabs) {
      if (entry.ts < cutoff) {
        this.peerTabs.delete(id);
      }
    }
  }

  private computeMergedState(): ReportedPresenceState {
    this.pruneStalePeers();
    if (this.ownTabState === 'active') return 'active';
    for (const entry of this.peerTabs.values()) {
      if (entry.state === 'active') return 'active';
    }
    return 'away';
  }

  private isLeader(): boolean {
    this.pruneStalePeers();
    for (const peerTabId of this.peerTabs.keys()) {
      if (peerTabId < this.tabId) return false;
    }
    return true;
  }

  private recomputeAndSync(options: { forceSend: boolean }): void {
    if (!this.running || this.tornDown) return;
    if (this.disabled) {
      this.updateLocalState('disabled');
      this.clearHeartbeatTimer();
      return;
    }

    const merged = this.computeMergedState();
    if (this.disconnected) {
      this.updateLocalState('unknown');
      this.clearHeartbeatTimer();
      return;
    }

    this.updateLocalState(merged);

    if (!this.isLeader()) {
      this.clearHeartbeatTimer();
      return;
    }

    const stateChanged = this.lastSentState !== merged;
    if (options.forceSend || stateChanged) {
      this.clearHeartbeatTimer();
      void this.sendUpsert(merged);
    } else if (this.heartbeatTimer === null) {
      this.scheduleHeartbeat(merged);
    }
  }

  private async sendUpsert(state: ReportedPresenceState): Promise<void> {
    if (!this.running || this.tornDown || this.disabled || this.disconnected) return;
    if (!this.isLeader()) return;

    this.lastSentState = state;
    try {
      const res = await this.upsertFetch(browserPath('/api/v1/presence'), {
        method: 'POST',
        credentials: 'include',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          clientId: this.clientId,
          state,
        }),
      });

      if (!this.running || this.tornDown) return;

      if (res.ok) {
        let serverState: string | undefined;
        try {
          const data = (await res.json()) as { state?: string };
          serverState = data?.state;
        } catch {
          // Ignore non-JSON body on 200.
        }

        if (serverState === 'disabled') {
          this.applyVisibilityPreference('hidden', true);
          return;
        }

        // Preserve local-browser state (never overwrite with cross-device
        // aggregate returned by server).
        if (!this.disabled && !this.disconnected) {
          const currentMerged = this.computeMergedState();
          this.updateLocalState(currentMerged);
          if (this.isLeader()) {
            this.scheduleHeartbeat(currentMerged);
          }
        }
        return;
      }

      if (res.status === 404 || res.status === 401 || res.status === 403) {
        // Experiment disabled or unauthorized/inactive session: stop and invalidate.
        this.clearHeartbeatTimer();
        this.lastSentState = null;
        this.updateLocalState('unknown');
        return;
      }

      if (res.status === 429) {
        const retryAfterRaw = res.headers?.get?.('Retry-After');
        const retrySecs = retryAfterRaw ? Number.parseInt(retryAfterRaw, 10) : Number.NaN;
        const currentMerged = this.computeMergedState();
        if (this.isLeader() && !this.disabled && !this.disconnected) {
          if (Number.isFinite(retrySecs) && retrySecs > 0) {
            this.scheduleHeartbeatDelay(retrySecs * 1000);
          } else {
            this.scheduleHeartbeat(currentMerged);
          }
        }
        return;
      }

      // Transient 5xx: keep retrying on normal heartbeat cadence.
      if (this.isLeader() && !this.disabled && !this.disconnected) {
        this.scheduleHeartbeat(this.computeMergedState());
      }
    } catch {
      if (!this.running || this.tornDown) return;
      // Network drop: invalidate stale active state and schedule a retry on the
      // next heartbeat cadence so transient request errors self-heal even when
      // browser online/SSE state never transitions.
      this.lastSentState = null;
      if (!this.disabled) {
        this.updateLocalState('unknown');
      }
      if (this.isLeader() && !this.disabled && !this.disconnected) {
        this.scheduleHeartbeat(this.computeMergedState());
      }
    }
  }

  private scheduleHeartbeat(state: ReportedPresenceState): void {
    const base = state === 'active' ? this.activeHeartbeatMs : this.awayHeartbeatMs;
    const jitter = (this.random() * 2 - 1) * base * HEARTBEAT_JITTER_RATIO;
    const delay = Math.max(1000, Math.round(base + jitter));
    this.scheduleHeartbeatDelay(delay);
  }

  private scheduleHeartbeatDelay(delayMs: number): void {
    this.clearHeartbeatTimer();
    this.heartbeatTimer = setTimeout(() => {
      this.heartbeatTimer = null;
      if (!this.running || this.tornDown || this.disabled || this.disconnected) return;
      if (!this.isLeader()) return;
      // Refresh peer tab liveness so live tabs do not expire while idle.
      this.broadcast({
        type: 'poll',
        accountId: this.accountId,
        tabId: this.tabId,
        ts: this.wallNow(),
      });
      this.broadcastOwnState();
      void this.sendUpsert(this.computeMergedState());
    }, delayMs);
  }

  private armIdleTimer(delayMs: number): void {
    this.clearIdleTimer();
    const wait = Math.max(0, Math.ceil(delayMs));
    this.idleTimer = setTimeout(() => {
      this.idleTimer = null;
      if (!this.running || this.tornDown || this.disabled) return;
      if (this.doc.visibilityState !== 'visible') return;
      const elapsed = this.perfNow() - this.lastInteractionAt;
      if (elapsed < this.idleTimeoutMs) {
        this.armIdleTimer(this.idleTimeoutMs - elapsed);
        return;
      }
      if (this.ownTabState !== 'away') {
        this.ownTabState = 'away';
        this.broadcastOwnState();
        this.recomputeAndSync({ forceSend: false });
      }
    }, wait);
  }

  private clearIdleTimer(): void {
    if (this.idleTimer !== null) {
      clearTimeout(this.idleTimer);
      this.idleTimer = null;
    }
  }

  private clearHiddenGraceTimer(): void {
    if (this.hiddenGraceTimer !== null) {
      clearTimeout(this.hiddenGraceTimer);
      this.hiddenGraceTimer = null;
    }
  }

  private clearHeartbeatTimer(): void {
    if (this.heartbeatTimer !== null) {
      clearTimeout(this.heartbeatTimer);
      this.heartbeatTimer = null;
    }
  }

  private clearTimers(): void {
    this.clearIdleTimer();
    this.clearHiddenGraceTimer();
    this.clearHeartbeatTimer();
  }

  private broadcastOwnState(): void {
    this.broadcast({
      type: 'state',
      accountId: this.accountId,
      tabId: this.tabId,
      state: this.ownTabState,
      ts: this.wallNow(),
    });
  }

  private broadcast(msg: PresenceChannelMessage): void {
    if (!this.channel) return;
    try {
      this.channel.postMessage(msg);
    } catch {
      // Channel may be closed during teardown.
    }
  }

  private updateLocalState(next: LocalPresenceState): void {
    if (this.localState === next) return;
    this.localState = next;
    if (this.onLocalStateChangeHook) {
      try {
        this.onLocalStateChangeHook(next);
      } catch {
        // Isolate subscriber errors.
      }
    }
    for (const cb of [...this.subscribers]) {
      try {
        cb(next);
      } catch {
        // Isolate subscriber errors.
      }
    }
  }
}

// ---------------------------------------------------------------------------
// Module-level singleton & passive read-only local consumer hook (§3.6)
// ---------------------------------------------------------------------------

let activeController: PresenceController | null = null;
let singletonLocalState: LocalPresenceState = 'unknown';
const singletonSubscribers = new Set<(state: LocalPresenceState) => void>();

function setSingletonLocalState(next: LocalPresenceState): void {
  if (singletonLocalState === next) return;
  singletonLocalState = next;
  for (const cb of [...singletonSubscribers]) {
    try {
      cb(next);
    } catch {
      // Isolate subscriber errors.
    }
  }
}

/**
 * Passive, read-only local-browser presence getter for optional consumers.
 * Never starts tracking, registers listeners, or sends heartbeats.
 * Always reflects current-account, local-browser state only (never cross-device aggregate).
 */
export function getLocalPresenceState(): LocalPresenceState {
  return singletonLocalState;
}

/**
 * Passive, read-only subscription to local-browser presence state changes.
 * Never starts tracking, registers listeners, or sends heartbeats.
 */
export function onLocalPresenceChange(cb: (state: LocalPresenceState) => void): () => void {
  singletonSubscribers.add(cb);
  return () => {
    singletonSubscribers.delete(cb);
  };
}

/** Starts (or replaces) the singleton PresenceController for the signed-in user. */
export function startPresenceController(options: PresenceControllerOptions): PresenceController {
  if (activeController) {
    activeController.setSingletonListener(null);
    activeController.stop();
    activeController = null;
  }
  const controller = new PresenceController(options);
  controller.setSingletonListener(setSingletonLocalState);
  activeController = controller;
  controller.start();
  return controller;
}

/** Synchronously tears down the singleton PresenceController if started. */
export function teardownPresenceController(reason: PresenceTeardownReason): void {
  if (!activeController) {
    setSingletonLocalState('unknown');
    return;
  }
  const controller = activeController;
  activeController = null;
  controller.teardown(reason);
  controller.setSingletonListener(null);
  setSingletonLocalState('unknown');
}

/** @internal test-only: resets singleton controller and subscriber state between tests. */
export function resetPresenceControllerForTests(): void {
  if (activeController) {
    activeController.setSingletonListener(null);
    activeController.stop();
    activeController = null;
  }
  singletonSubscribers.clear();
  singletonLocalState = 'unknown';
}
