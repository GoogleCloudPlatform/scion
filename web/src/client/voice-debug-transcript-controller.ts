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
 * In-memory controller for the opt-in Voice debug transcript log (`ptone/scion#12597`).
 *
 * Hard invariants:
 * - Volatile JS memory only: ZERO writes to localStorage, sessionStorage,
 *   IndexedDB, Cache API, or Service Workers.
 * - Default OFF on fresh load; active state is always Hub-authoritative.
 * - Single explicit lifecycle state enum (`VoiceDebugLifecyclePhase`) + single
 *   reconciliation choke point (`reconcileLifecycleState`) so UI booleans
 *   (`localReportingStopped`, `hubStopConfirmed`, `stopUnconfirmed`,
 *   `offPageFenced`) and `canReportPlaybackStatus()` are derived without
 *   impossible flag combinations.
 * - Subscribes to `ACCOUNT_TEARDOWN_EVENT` and `VoiceController` lifecycle so
 *   account changes / sign-out / teardown immediately wipe all entries and views.
 * - Cross-tab `BroadcastChannel` sends metadata-only signals (`cleared` /
 *   `status_changed`) — NEVER transcript text.
 * - All API calls pass `cache: 'no-store'`.
 * - Leaving `/voice` immediately halts local playback reporting, fences
 *   subsequent off-page turns, and requests server Stop (including when
 *   `/status` or `/start` is still in flight) without touching the global
 *   microphone or ending the voice session.
 */

import { apiFetch, extractApiError } from './api.js';
import { ACCOUNT_TEARDOWN_EVENT } from '../utils/auth.js';
import {
  FEATURE_FLAGS_CHANGED_EVENT,
  voiceDebugTranscriptEnabled,
} from '../utils/feature-flags.js';
import { onVoiceAccountTeardown } from './voice-controller.js';
import {
  notifyDebugExplicitStart,
  onDebugLeaseFenced,
  onDebugSessionLost,
  setDebugReportingGate,
} from './voice-debug-transcript-wire.js';
import {
  DEFAULT_VOICE_DEBUG_STATUS,
  EXPORT_NON_EXPIRY_NOTICE,
  type VoiceDebugClearedReason,
  type VoiceDebugLifecyclePhase,
  type VoiceDebugTranscriptControllerState,
  type VoiceDebugTranscriptDeleteResponse,
  type VoiceDebugTranscriptEntriesResponse,
  type VoiceDebugTranscriptEntry,
  type VoiceDebugTranscriptExportPayload,
  type VoiceDebugTranscriptFieldKey,
  type VoiceDebugTranscriptRedactedEntry,
  type VoiceDebugTranscriptStatus,
} from './voice-debug-transcript-types.js';
import type { VoiceConnectionState } from './voice-events.js';

const BASE_PATH = '/api/v1/voice/debug-transcripts';
export const VOICE_DEBUG_BROADCAST_CHANNEL = 'scion-voice-debug-transcript';

type CrossTabMessage =
  | {
      readonly type: 'cleared';
      readonly reason: Exclude<VoiceDebugClearedReason, null>;
      readonly senderId: string;
    }
  | {
      readonly type: 'status_changed';
      readonly active: boolean;
      readonly logSessionId: string | null;
      readonly stoppedAt: string | null;
      readonly stopUnconfirmed: boolean;
      readonly senderId: string;
    };

export type VoiceDebugTranscriptListener = (state: VoiceDebugTranscriptControllerState) => void;

export interface VoiceDebugTranscriptControllerOptions {
  /** Clock seam for deterministic expiry tests. */
  now?: () => number;
  /** Optional BroadcastChannel factory for unit tests. */
  createChannel?: (name: string) => BroadcastChannel | null;
}

let instanceCounter = 0;

function defaultCreateChannel(name: string): BroadcastChannel | null {
  if (typeof BroadcastChannel === 'undefined') return null;
  try {
    return new BroadcastChannel(name);
  } catch {
    return null;
  }
}

export class VoiceDebugTranscriptController {
  private readonly senderId = `vdt_${++instanceCounter}_${Math.random().toString(36).slice(2, 8)}`;
  private readonly now: () => number;
  private readonly listeners = new Set<VoiceDebugTranscriptListener>();
  private readonly channel: BroadcastChannel | null;

  /** Single authoritative lifecycle phase for capture & stop fencing. */
  private lifecycle: VoiceDebugLifecyclePhase = 'inactive';
  /** Whether the initiating `/voice` page is currently mounted. */
  private pageMounted = true;

  private status: VoiceDebugTranscriptStatus = { ...DEFAULT_VOICE_DEBUG_STATUS };
  private statusLoaded = false;
  private entries: readonly VoiceDebugTranscriptEntry[] = [];
  private loadingStatus = false;
  private starting = false;
  private stopping = false;
  private loadingEntries = false;
  private deleting = false;
  private exporting = false;
  private error: string | null = null;
  private clearedReason: VoiceDebugClearedReason = null;

  private lastConnectionState: VoiceConnectionState | null = null;
  private captureExpiryTimer: ReturnType<typeof setTimeout> | null = null;
  private retentionExpiryTimer: ReturnType<typeof setTimeout> | null = null;
  /** Monotonic epoch bumped on every wipeInMemory() to invalidate all in-flight requests. */
  private wipeEpoch = 0;
  /** Monotonic epoch bumped on fetchStatus/start/stop/delete/wipe to supersede stale status reads. */
  private statusEpoch = 0;
  private lastStatusFetchEpoch = 0;
  /**
   * Set when the voice WebSocket fenced the lease (decode error, inactive frame,
   * socket loss). HTTP status can never clear it; only an explicit Start does.
   */
  private wsFenced = false;
  /**
   * Bumped by every event that invalidates an in-flight Start (a newer Start,
   * Stop, WS fence, unmount, socket loss, teardown). Re-arming happens only when
   * a Start response succeeds while its token is still current.
   */
  private startToken = 0;
  /** Monotonic epoch bumped on loadEntries/wipe to supersede stale entry list reads. */
  private entriesEpoch = 0;

  private readonly onAccountTeardownEvent = (): void => {
    this.handleAccountTeardown();
  };

  private readonly onFeatureFlagsChangedEvent = (): void => {
    if (!voiceDebugTranscriptEnabled()) {
      this.wipeInMemory('expired', false);
    }
  };

  private readonly onPageHideEvent = (): void => {
    const shouldStop =
      this.status.active || this.lifecycle === 'active' || this.lifecycle === 'stop_unconfirmed';
    if (shouldStop) {
      void this.stopLog();
    }
    this.wipeInMemory('expired', false);
  };

  private unsubscribeAccountTeardown: (() => void) | null = null;
  private readonly reportingGate = (): boolean => this.canReportPlaybackStatus();
  private unsubscribeLeaseFence: (() => void) | null = null;
  private unsubscribeSessionLost: (() => void) | null = null;

  private readonly onChannelMessage = (ev: MessageEvent): void => {
    const data = ev.data as CrossTabMessage | null | undefined;
    if (!data || typeof data !== 'object' || data.senderId === this.senderId) return;
    if (data.type === 'cleared') {
      this.wipeInMemory(data.reason, false);
      return;
    }
    if (data.type === 'status_changed') {
      if (!this.pageMounted && data.active) {
        // Ignore another tab starting a log while /voice is unmounted in this tab;
        // returning to /voice reconciles via onVoicePageMounted().
        return;
      }
      if (!data.active) {
        this.lifecycle = data.stoppedAt ? 'stop_confirmed' : 'inactive';
      } else if (data.stopUnconfirmed) {
        this.lifecycle = 'stop_unconfirmed';
      } else {
        this.clearedReason = null;
        if (this.lifecycle === 'inactive' || this.lifecycle === 'stop_confirmed') {
          this.lifecycle = 'active';
        }
      }
      this.notify();
      void this.fetchStatus();
    }
  };

  constructor(opts: VoiceDebugTranscriptControllerOptions = {}) {
    this.now = opts.now ?? (() => Date.now());
    this.channel = (opts.createChannel ?? defaultCreateChannel)(VOICE_DEBUG_BROADCAST_CHANNEL);
    if (this.channel) {
      this.channel.addEventListener('message', this.onChannelMessage);
    }
    setDebugReportingGate(this.reportingGate);
    this.unsubscribeLeaseFence = onDebugLeaseFenced(() => this.fenceFromWebSocket());
    this.unsubscribeSessionLost = onDebugSessionLost(() => {
      ++this.startToken;
    });
    this.unsubscribeAccountTeardown = onVoiceAccountTeardown(() => {
      this.handleAccountTeardown();
    });
    if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
      window.addEventListener(ACCOUNT_TEARDOWN_EVENT, this.onAccountTeardownEvent);
      window.addEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.onFeatureFlagsChangedEvent);
      window.addEventListener('pagehide', this.onPageHideEvent);
    }
  }

  getState(): VoiceDebugTranscriptControllerState {
    const localReportingStopped = this.lifecycle !== 'active';
    const hubStopConfirmed = this.lifecycle === 'stop_confirmed';
    const stopUnconfirmed = this.lifecycle === 'stop_unconfirmed';
    const offPageFenced =
      !this.pageMounted ||
      this.lifecycle === 'unmount_pending_stop' ||
      this.lifecycle === 'stopping';

    return {
      lifecycle: this.lifecycle,
      pageMounted: this.pageMounted,
      status: this.status,
      statusLoaded: this.statusLoaded,
      entries: this.entries,
      loadingStatus: this.loadingStatus,
      starting: this.starting,
      stopping: this.stopping,
      loadingEntries: this.loadingEntries,
      deleting: this.deleting,
      exporting: this.exporting,
      localReportingStopped,
      hubStopConfirmed,
      stopUnconfirmed,
      offPageFenced,
      error: this.error,
      clearedReason: this.clearedReason,
    };
  }

  subscribe(listener: VoiceDebugTranscriptListener): () => void {
    this.listeners.add(listener);
    listener(this.getState());
    return () => {
      this.listeners.delete(listener);
    };
  }

  /**
   * Browser-side playback-status reporting fence hook (whose WS
   * `debug.playback.status` sender wires in Slice 2 / integration).
   *
   * Returns true strictly when `/voice` is mounted, lifecycle is `'active'`,
   * Hub status is active, and `capture_expires_at` has not passed.
   */
  canReportPlaybackStatus(): boolean {
    if (this.wsFenced) return false;
    if (!this.pageMounted || this.lifecycle !== 'active' || !this.status.active) return false;
    if (this.status.capture_expires_at) {
      const cutoff = Date.parse(this.status.capture_expires_at);
      if (Number.isFinite(cutoff) && this.now() >= cutoff) {
        return false;
      }
    }
    return true;
  }

  /**
   * Tracks VoiceController connection transitions. On reconnect, reconciles
   * Hub-authoritative status without ever extending capture_expires_at or
   * expires_at, and preserves persistent `Stop unconfirmed · Retry stop` if
   * the server still reports capture active after a failed Stop.
   */
  onVoiceConnectionStateChanged(next: VoiceConnectionState): void {
    const prev = this.lastConnectionState;
    this.lastConnectionState = next;
    if (next === 'connected' && prev !== null && prev !== 'connected') {
      void this.fetchStatus();
    }
  }

  /**
   * Called when mounting or returning to `/voice`.
   * Never clears an in-flight, pending-unmount, or unconfirmed stop fence, and
   * never auto-restarts logging.
   */
  onVoicePageMounted(): void {
    this.pageMounted = true;
    this.notify();
    void this.fetchStatus();
  }

  /**
   * Called when navigating away from `/voice` (unmount).
   * Immediately halts local playback reporting, fences subsequent off-page
   * turns (including in-flight turns), and requests server Stop — or records
   * `unmount_pending_stop` when `/status` or `/start` is still unresolved so
   * the choke point stops as soon as active state is discovered — without
   * changing the global microphone or ending the voice session.
   */
  onVoicePageUnmounted(): void {
    this.pageMounted = false;
    ++this.startToken;

    if (
      this.status.active ||
      this.lifecycle === 'active' ||
      this.lifecycle === 'stopping' ||
      this.lifecycle === 'stop_unconfirmed'
    ) {
      this.lifecycle = 'stopping';
      this.notify();
      void this.stopLog();
      return;
    }

    if (this.starting || !this.statusLoaded || this.loadingStatus) {
      this.lifecycle = 'unmount_pending_stop';
      this.notify();
      return;
    }

    this.notify();
  }

  /**
   * WS lease fence: halts playback-status reporting synchronously and supersedes
   * in-flight status reads so a stale GET cannot flip reporting back on. The
   * lifecycle itself is reconciled from HTTP status.
   */
  private fenceFromWebSocket(): void {
    this.wsFenced = true;
    ++this.startToken;
    ++this.statusEpoch;
    this.notify();
    if (this.statusLoaded) void this.fetchStatus();
  }

  /** Immediately wipes all volatile transcript state on sign-out / account change. */
  handleAccountTeardown(): void {
    this.wipeInMemory('account_teardown', true);
  }

  clearError(): void {
    if (this.error !== null) {
      this.error = null;
      this.notify();
    }
  }

  async fetchStatus(): Promise<VoiceDebugTranscriptStatus | null> {
    const wipe = this.wipeEpoch;
    const seq = ++this.statusEpoch;
    this.lastStatusFetchEpoch = seq;
    this.loadingStatus = true;
    this.notify();
    let triggerStop = false;
    try {
      const res = await apiFetch(`${BASE_PATH}/status`, {
        method: 'GET',
        cache: 'no-store',
        authErrors: 'caller',
      });
      if (wipe !== this.wipeEpoch || seq !== this.statusEpoch) return null;
      if (res.status === 401 || res.status === 403) {
        this.wipeInMemory('account_teardown', false);
        return null;
      }
      if (res.status === 404 || res.status === 410) {
        this.wipeInMemory('expired', false);
        return null;
      }
      if (!res.ok) {
        const msg = await extractApiError(res, 'Could not check debug transcript status.');
        if (wipe !== this.wipeEpoch || seq !== this.statusEpoch) return null;
        this.error = msg;
        return null;
      }
      const next = (await res.json()) as VoiceDebugTranscriptStatus;
      if (wipe !== this.wipeEpoch || seq !== this.statusEpoch) return null;
      triggerStop = this.reconcileLifecycleState(next);
      return next;
    } catch {
      if (wipe !== this.wipeEpoch || seq !== this.statusEpoch) return null;
      // Preserve existing authoritative state (especially stop_unconfirmed and
      // unmount_pending_stop) when offline; never fabricate or dismiss warnings.
      return null;
    } finally {
      if (wipe === this.wipeEpoch && seq === this.lastStatusFetchEpoch) {
        this.loadingStatus = false;
        this.notify();
      }
      if (triggerStop && wipe === this.wipeEpoch) {
        void this.stopLog();
      }
    }
  }

  async startLog(): Promise<boolean> {
    if (this.starting) return false;
    const startToken = ++this.startToken;
    const wipe = this.wipeEpoch;
    // Supersede any earlier in-flight fetchStatus() so stale status cannot overwrite start.
    ++this.statusEpoch;
    this.starting = true;
    this.error = null;
    this.clearedReason = null;
    // Explicit user opt-in while mounted starts a fresh capture intent.
    if (this.pageMounted && this.lifecycle !== 'unmount_pending_stop') {
      this.lifecycle = 'inactive';
    }
    this.notify();
    let triggerStop = false;
    try {
      const res = await apiFetch(`${BASE_PATH}/start`, {
        method: 'POST',
        cache: 'no-store',
        authErrors: 'caller',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({}),
      });
      if (wipe !== this.wipeEpoch) return false;
      if (!res.ok) {
        const fallback =
          res.status === 503
            ? 'Could not start transcript log: server storage encryption is unavailable.'
            : 'Could not start transcript log. Try again.';
        const msg = await extractApiError(res, fallback);
        if (wipe !== this.wipeEpoch) return false;
        if (this.lifecycle === 'unmount_pending_stop') {
          this.lifecycle = 'inactive';
        }
        this.error = msg;
        return false;
      }
      const next = (await res.json()) as VoiceDebugTranscriptStatus;
      if (wipe !== this.wipeEpoch) return false;
      triggerStop = this.reconcileLifecycleState(next);
      if (next.active && !triggerStop && startToken === this.startToken) {
        // Only a successful, still-current Start re-arms WS reporting.
        this.wsFenced = false;
        notifyDebugExplicitStart();
      }
      this.broadcast({
        type: 'status_changed',
        active: next.active,
        logSessionId: next.log_session_id,
        stoppedAt: next.stopped_at,
        stopUnconfirmed: this.lifecycle === 'stop_unconfirmed',
        senderId: this.senderId,
      });
      return !triggerStop && this.lifecycle === 'active';
    } catch {
      if (wipe !== this.wipeEpoch) return false;
      if (this.lifecycle === 'unmount_pending_stop') {
        this.lifecycle = 'inactive';
      }
      this.error = 'Connection failed. Could not start transcript log. Try again.';
      return false;
    } finally {
      if (wipe === this.wipeEpoch) {
        this.starting = false;
        this.notify();
        if (triggerStop) {
          void this.stopLog();
        }
      }
    }
  }

  async stopLog(): Promise<boolean> {
    // Immediately halt local browser playback-status reporting before network round-trip.
    this.lifecycle = 'stopping';
    ++this.startToken;
    // Supersede any earlier in-flight fetchStatus() so stale active:true cannot flip stop_confirmed back to active.
    ++this.statusEpoch;
    if (this.stopping) {
      this.notify();
      return false;
    }
    const wipe = this.wipeEpoch;
    this.stopping = true;
    this.error = null;
    this.notify();
    try {
      const res = await apiFetch(`${BASE_PATH}/stop`, {
        method: 'POST',
        cache: 'no-store',
        authErrors: 'caller',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({}),
      });
      if (wipe !== this.wipeEpoch) return false;
      if (!res.ok) {
        const msg = await extractApiError(
          res,
          'Local reporting stopped, but server stop is not yet confirmed.'
        );
        if (wipe !== this.wipeEpoch) return false;
        this.lifecycle = 'stop_unconfirmed';
        this.error = msg;
        this.broadcast({
          type: 'status_changed',
          active: this.status.active,
          logSessionId: this.status.log_session_id,
          stoppedAt: this.status.stopped_at,
          stopUnconfirmed: true,
          senderId: this.senderId,
        });
        return false;
      }
      const next = (await res.json()) as VoiceDebugTranscriptStatus;
      if (wipe !== this.wipeEpoch) return false;
      this.lifecycle = 'stop_confirmed';
      this.reconcileLifecycleState(next);
      this.broadcast({
        type: 'status_changed',
        active: false,
        logSessionId: next.log_session_id,
        stoppedAt: next.stopped_at,
        stopUnconfirmed: false,
        senderId: this.senderId,
      });
      return true;
    } catch {
      if (wipe !== this.wipeEpoch) return false;
      this.lifecycle = 'stop_unconfirmed';
      this.error = 'Local reporting stopped, but server stop is not yet confirmed.';
      this.broadcast({
        type: 'status_changed',
        active: this.status.active,
        logSessionId: this.status.log_session_id,
        stoppedAt: this.status.stopped_at,
        stopUnconfirmed: true,
        senderId: this.senderId,
      });
      return false;
    } finally {
      if (wipe === this.wipeEpoch) {
        this.stopping = false;
        this.notify();
      }
    }
  }

  async loadEntries(): Promise<readonly VoiceDebugTranscriptEntry[] | null> {
    const wipe = this.wipeEpoch;
    const seq = ++this.entriesEpoch;
    this.loadingEntries = true;
    this.error = null;
    this.notify();
    try {
      const res = await apiFetch(`${BASE_PATH}/entries`, {
        method: 'GET',
        cache: 'no-store',
        authErrors: 'caller',
      });
      if (wipe !== this.wipeEpoch || seq !== this.entriesEpoch) return null;
      if (res.status === 404 || res.status === 410) {
        this.wipeInMemory('expired', false);
        return [];
      }
      if (res.status === 401 || res.status === 403) {
        this.wipeInMemory('account_teardown', false);
        return null;
      }
      if (!res.ok) {
        const msg = await extractApiError(res, 'Could not load debug transcript entries.');
        if (wipe !== this.wipeEpoch || seq !== this.entriesEpoch) return null;
        this.error = msg;
        return null;
      }
      const data = (await res.json()) as VoiceDebugTranscriptEntriesResponse;
      if (wipe !== this.wipeEpoch || seq !== this.entriesEpoch) return null;
      const nowMs = this.now();
      const nonExpired = (data.entries ?? []).filter((e) => {
        const exp = Date.parse(e.expires_at);
        return !Number.isFinite(exp) || exp > nowMs;
      });
      this.entries = nonExpired;
      if (data.expires_at && !this.status.expires_at) {
        this.status = { ...this.status, expires_at: data.expires_at };
      }
      this.scheduleTimers();
      return this.entries;
    } catch {
      if (wipe !== this.wipeEpoch || seq !== this.entriesEpoch) return null;
      this.error = 'Connection failed. Could not load debug transcript entries.';
      return null;
    } finally {
      if (wipe === this.wipeEpoch && seq === this.entriesEpoch) {
        this.loadingEntries = false;
        this.notify();
      }
    }
  }

  async deleteLog(sessionId?: string | null): Promise<boolean> {
    if (this.deleting) return false;
    const wipe = this.wipeEpoch;
    ++this.statusEpoch;
    this.deleting = true;
    this.error = null;
    this.notify();
    try {
      const targetId = sessionId ?? this.status.log_session_id;
      const url = targetId ? `${BASE_PATH}/sessions/${encodeURIComponent(targetId)}` : BASE_PATH;
      const res = await apiFetch(url, {
        method: 'DELETE',
        cache: 'no-store',
        authErrors: 'caller',
      });
      if (wipe !== this.wipeEpoch) return false;
      if (!res.ok) {
        const msg = await extractApiError(res, 'Could not delete debug transcript log. Try again.');
        if (wipe !== this.wipeEpoch) return false;
        this.error = msg;
        return false;
      }
      const body = (await res.json()) as VoiceDebugTranscriptDeleteResponse;
      if (wipe !== this.wipeEpoch) return false;
      if (!body.deleted) {
        this.error = 'Server did not confirm deletion of the debug transcript log.';
        return false;
      }
      this.wipeInMemory('deleted', true);
      return true;
    } catch {
      if (wipe !== this.wipeEpoch) return false;
      this.error = 'Connection failed. Could not delete debug transcript log. Try again.';
      return false;
    } finally {
      if (wipe === this.wipeEpoch) {
        this.deleting = false;
        this.notify();
      }
    }
  }

  /**
   * Builds a local, read-only redacted preview for the selected entry IDs
   * without performing any export or network side effect.
   */
  buildRedactedPreview(
    selectedEntryIds: ReadonlySet<string>,
    redactFields: ReadonlySet<VoiceDebugTranscriptFieldKey>
  ): VoiceDebugTranscriptExportPayload {
    const redactList = Array.from(redactFields).sort();
    const entries: VoiceDebugTranscriptRedactedEntry[] = this.entries
      .filter((entry) => selectedEntryIds.has(entry.entry_id))
      .map((entry) => {
        const redacted: {
          entry_id: string;
          log_session_id: string;
          turn_group_key: string;
          attempt_seq: number;
          entry_kind: VoiceDebugTranscriptEntry['entry_kind'];
          created_at: string;
          expires_at: string;
          conn_ref?: string | null;
          turn_ref?: string | null;
          reply_ref?: string | null;
          play_ref?: string | null;
          user_input_transcription?: VoiceDebugTranscriptEntry['user_input_transcription'];
          translation?: VoiceDebugTranscriptEntry['translation'];
          intended_speech?: VoiceDebugTranscriptEntry['intended_speech'];
          provider_output_transcript?: VoiceDebugTranscriptEntry['provider_output_transcript'];
          browser_playback_status?: VoiceDebugTranscriptEntry['browser_playback_status'];
        } = {
          entry_id: entry.entry_id,
          log_session_id: entry.log_session_id,
          turn_group_key: entry.turn_group_key,
          attempt_seq: entry.attempt_seq,
          entry_kind: entry.entry_kind,
          created_at: entry.created_at,
          expires_at: entry.expires_at,
          ...(entry.conn_ref !== undefined ? { conn_ref: entry.conn_ref } : {}),
          ...(entry.turn_ref !== undefined ? { turn_ref: entry.turn_ref } : {}),
          ...(entry.reply_ref !== undefined ? { reply_ref: entry.reply_ref } : {}),
          ...(entry.play_ref !== undefined ? { play_ref: entry.play_ref } : {}),
        };
        if (!redactFields.has('user_input_transcription')) {
          redacted.user_input_transcription = entry.user_input_transcription;
        }
        if (!redactFields.has('translation')) {
          redacted.translation = entry.translation;
        }
        if (!redactFields.has('intended_speech')) {
          redacted.intended_speech = entry.intended_speech;
        }
        if (!redactFields.has('provider_output_transcript')) {
          redacted.provider_output_transcript = entry.provider_output_transcript;
        }
        if (!redactFields.has('browser_playback_status')) {
          redacted.browser_playback_status = entry.browser_playback_status;
        }
        return redacted;
      });

    return {
      exported_at: new Date(this.now()).toISOString(),
      redacted_fields: redactList,
      notice: EXPORT_NON_EXPIRY_NOTICE,
      entries,
    };
  }

  /**
   * Revalidates ownership, standing, and expiry against Hub (`POST .../export`)
   * before returning the redacted payload for local download/copy.
   * On 404/410/403, immediately clears in-memory entries & preview and returns null.
   */
  async confirmExport(
    selectedEntryIds: readonly string[],
    redactFields: readonly VoiceDebugTranscriptFieldKey[]
  ): Promise<VoiceDebugTranscriptExportPayload | null> {
    if (selectedEntryIds.length === 0 || this.exporting) return null;
    const wipe = this.wipeEpoch;
    this.exporting = true;
    this.error = null;
    this.notify();
    try {
      const res = await apiFetch(`${BASE_PATH}/export`, {
        method: 'POST',
        cache: 'no-store',
        authErrors: 'caller',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          entry_ids: selectedEntryIds,
          redact_fields: redactFields,
        }),
      });
      if (wipe !== this.wipeEpoch) return null;
      if (res.status === 404 || res.status === 410 || res.status === 403 || res.status === 401) {
        this.wipeInMemory(
          res.status === 401 || res.status === 403 ? 'account_teardown' : 'expired',
          false
        );
        this.error = 'Selected entries expired or are no longer accessible. Nothing was exported.';
        this.notify();
        return null;
      }
      if (!res.ok) {
        const msg = await extractApiError(
          res,
          'Could not export selected entries. Nothing was exported.'
        );
        if (wipe !== this.wipeEpoch) return null;
        this.error = msg;
        return null;
      }
      const payload = (await res.json()) as VoiceDebugTranscriptExportPayload;
      if (wipe !== this.wipeEpoch) return null;
      return payload;
    } catch {
      if (wipe !== this.wipeEpoch) return null;
      this.error = 'Connection failed. Nothing was exported.';
      return null;
    } finally {
      if (wipe === this.wipeEpoch) {
        this.exporting = false;
        this.notify();
      }
    }
  }

  dispose(): void {
    this.clearTimers();
    if (this.channel) {
      this.channel.removeEventListener('message', this.onChannelMessage);
      try {
        this.channel.close();
      } catch {
        // ignore
      }
    }
    this.unsubscribeAccountTeardown?.();
    this.unsubscribeAccountTeardown = null;
    this.unsubscribeLeaseFence?.();
    this.unsubscribeLeaseFence = null;
    this.unsubscribeSessionLost?.();
    this.unsubscribeSessionLost = null;
    ++this.startToken;
    setDebugReportingGate(null, this.reportingGate);
    if (typeof window !== 'undefined' && typeof window.removeEventListener === 'function') {
      window.removeEventListener(ACCOUNT_TEARDOWN_EVENT, this.onAccountTeardownEvent);
      window.removeEventListener(FEATURE_FLAGS_CHANGED_EVENT, this.onFeatureFlagsChangedEvent);
      window.removeEventListener('pagehide', this.onPageHideEvent);
    }
    this.listeners.clear();
  }

  /**
   * Single structural choke point reconciling Hub-authoritative status against
   * page presence and the explicit lifecycle phase.
   *
   * Returns `true` when the caller must immediately invoke `stopLog()`.
   */
  private reconcileLifecycleState(next: VoiceDebugTranscriptStatus): boolean {
    // Reconnect/reconciliation must never extend capture_expires_at or expires_at
    // for the same log_session_id.
    const sameSession =
      this.status.log_session_id !== null && this.status.log_session_id === next.log_session_id;
    const captureExpiresAt = sameSession
      ? earlierTimestamp(this.status.capture_expires_at, next.capture_expires_at)
      : next.capture_expires_at;
    const expiresAt = sameSession
      ? earlierTimestamp(this.status.expires_at, next.expires_at)
      : next.expires_at;

    const nowMs = this.now();
    const expired = Boolean(
      expiresAt && Number.isFinite(Date.parse(expiresAt)) && nowMs >= Date.parse(expiresAt)
    );
    if (expired) {
      this.wipeInMemory('expired', false);
      return false;
    }

    this.status = {
      ...next,
      capture_expires_at: captureExpiresAt,
      expires_at: expiresAt,
    };
    this.statusLoaded = true;
    this.clearedReason = null;

    if (!next.active) {
      this.lifecycle = next.stopped_at ? 'stop_confirmed' : 'inactive';
      this.scheduleTimers();
      return false;
    }

    // Hub reports active capture. Enforce the single page-scope stop invariant:
    // if /voice is unmounted or an unmount-stop was queued while status/start
    // was unresolved, never resume reporting — immediately transition to
    // 'stopping' and request server Stop.
    if (!this.pageMounted || this.lifecycle === 'unmount_pending_stop') {
      this.lifecycle = 'stopping';
      this.scheduleTimers();
      return true;
    }

    // If a stop is already in flight or previously failed, preserve that phase
    // so Retry stop stays visible and reporting stays fenced.
    if (this.lifecycle === 'stopping' || this.lifecycle === 'stop_unconfirmed') {
      this.scheduleTimers();
      return false;
    }

    this.lifecycle = 'active';
    this.scheduleTimers();
    return false;
  }

  private wipeInMemory(
    reason: Exclude<VoiceDebugClearedReason, null>,
    shouldBroadcast: boolean
  ): void {
    this.wipeEpoch++;
    ++this.startToken;
    this.statusEpoch++;
    this.entriesEpoch++;
    this.clearTimers();
    this.entries = [];
    this.status = { ...DEFAULT_VOICE_DEBUG_STATUS };
    this.statusLoaded = true;
    this.loadingStatus = false;
    this.starting = false;
    this.stopping = false;
    this.loadingEntries = false;
    this.deleting = false;
    this.exporting = false;
    this.error = null;
    this.lifecycle = 'inactive';
    this.clearedReason = reason;
    this.notify();
    if (shouldBroadcast) {
      this.broadcast({
        type: 'cleared',
        reason,
        senderId: this.senderId,
      });
    }
  }

  private scheduleTimers(): void {
    this.clearTimers();
    const nowMs = this.now();

    if (this.status.active && this.status.capture_expires_at) {
      const capMs = Date.parse(this.status.capture_expires_at);
      if (Number.isFinite(capMs)) {
        const delay = Math.max(0, capMs - nowMs);
        if (delay <= 2_147_483_647) {
          this.captureExpiryTimer = setTimeout(() => {
            this.status = {
              ...this.status,
              active: false,
              stopped_at: this.status.capture_expires_at,
              stop_reason: 'capture_expired',
            };
            this.lifecycle = 'stop_confirmed';
            this.notify();
          }, delay);
        }
      }
    }

    const expiryIso =
      this.status.expires_at ??
      (this.entries.length > 0
        ? this.entries.reduce<string | null>((min, e) => earlierTimestamp(min, e.expires_at), null)
        : null);
    if (expiryIso) {
      const expMs = Date.parse(expiryIso);
      if (Number.isFinite(expMs)) {
        const delay = Math.max(0, expMs - nowMs);
        if (delay <= 2_147_483_647) {
          this.retentionExpiryTimer = setTimeout(() => {
            this.wipeInMemory('expired', true);
          }, delay);
        }
      }
    }
  }

  private clearTimers(): void {
    if (this.captureExpiryTimer !== null) {
      clearTimeout(this.captureExpiryTimer);
      this.captureExpiryTimer = null;
    }
    if (this.retentionExpiryTimer !== null) {
      clearTimeout(this.retentionExpiryTimer);
      this.retentionExpiryTimer = null;
    }
  }

  private broadcast(msg: CrossTabMessage): void {
    if (!this.channel) return;
    try {
      this.channel.postMessage(msg);
    } catch {
      // Ignore closed channel
    }
  }

  private notify(): void {
    const snapshot = this.getState();
    for (const listener of this.listeners) {
      listener(snapshot);
    }
  }
}

function earlierTimestamp(a: string | null, b: string | null): string | null {
  if (!a) return b;
  if (!b) return a;
  const msA = Date.parse(a);
  const msB = Date.parse(b);
  if (!Number.isFinite(msA)) return b;
  if (!Number.isFinite(msB)) return a;
  return msA <= msB ? a : b;
}

let singletonDebugController: VoiceDebugTranscriptController | null = null;

export function getVoiceDebugTranscriptController(): VoiceDebugTranscriptController {
  if (!singletonDebugController) {
    singletonDebugController = new VoiceDebugTranscriptController();
  }
  return singletonDebugController;
}

/** @internal test-only: disposes and resets the singleton controller. */
export function resetVoiceDebugTranscriptControllerForTests(): void {
  singletonDebugController?.dispose();
  singletonDebugController = null;
}
