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
 * - Subscribes to `ACCOUNT_TEARDOWN_EVENT` and `VoiceController` lifecycle so
 *   account changes / sign-out / teardown immediately wipe all entries and views.
 * - Cross-tab `BroadcastChannel` sends metadata-only signals (`cleared` /
 *   `status_changed`) — NEVER transcript text.
 * - All API calls pass `cache: 'no-store'`.
 * - Leaving `/voice` immediately halts local playback reporting, fences
 *   subsequent off-page turns, and requests server Stop without touching the
 *   global microphone or ending the voice session.
 */

import { apiFetch, extractApiError } from './api.js';
import { ACCOUNT_TEARDOWN_EVENT } from '../utils/auth.js';
import {
  DEFAULT_VOICE_DEBUG_STATUS,
  EXPORT_NON_EXPIRY_NOTICE,
  type VoiceDebugClearedReason,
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

  private status: VoiceDebugTranscriptStatus = { ...DEFAULT_VOICE_DEBUG_STATUS };
  private statusLoaded = false;
  private entries: readonly VoiceDebugTranscriptEntry[] = [];
  private loadingStatus = false;
  private starting = false;
  private stopping = false;
  private loadingEntries = false;
  private deleting = false;
  private exporting = false;
  private localReportingStopped = false;
  private localStopRequested = false;
  private hubStopConfirmed = false;
  private stopUnconfirmed = false;
  private offPageFenced = false;
  private pageMounted = true;
  private stopAfterStart = false;
  private error: string | null = null;
  private clearedReason: VoiceDebugClearedReason = null;

  private lastConnectionState: VoiceConnectionState | null = null;
  private captureExpiryTimer: ReturnType<typeof setTimeout> | null = null;
  private retentionExpiryTimer: ReturnType<typeof setTimeout> | null = null;
  private requestSeq = 0;

  private readonly onAccountTeardownEvent = (): void => {
    this.handleAccountTeardown();
  };

  private readonly onChannelMessage = (ev: MessageEvent): void => {
    const data = ev.data as CrossTabMessage | null | undefined;
    if (!data || typeof data !== 'object' || data.senderId === this.senderId) return;
    if (data.type === 'cleared') {
      this.wipeInMemory(data.reason, false);
      return;
    }
    if (data.type === 'status_changed') {
      if (!data.active) {
        this.localReportingStopped = true;
      } else if (!data.stopUnconfirmed) {
        this.localStopRequested = false;
        this.localReportingStopped = false;
        this.hubStopConfirmed = false;
        this.clearedReason = null;
      }
      this.stopUnconfirmed = Boolean(data.stopUnconfirmed);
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
    if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
      window.addEventListener(ACCOUNT_TEARDOWN_EVENT, this.onAccountTeardownEvent);
    }
  }

  getState(): VoiceDebugTranscriptControllerState {
    return {
      status: this.status,
      statusLoaded: this.statusLoaded,
      entries: this.entries,
      loadingStatus: this.loadingStatus,
      starting: this.starting,
      stopping: this.stopping,
      loadingEntries: this.loadingEntries,
      deleting: this.deleting,
      exporting: this.exporting,
      localReportingStopped: this.localReportingStopped,
      hubStopConfirmed: this.hubStopConfirmed,
      stopUnconfirmed: this.stopUnconfirmed,
      offPageFenced: this.offPageFenced,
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
   * Returns true only when local browser playback-status reporting is permitted:
   * Hub-authoritative lease is active, local reporting has not been halted,
   * off-page fencing is not engaged, and capture_expires_at has not passed.
   */
  canReportPlaybackStatus(): boolean {
    if (!this.status.active) return false;
    if (this.localReportingStopped || this.offPageFenced || this.stopUnconfirmed) return false;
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
   * Called when returning to `/voice`: clears off-page fencing for future
   * user-initiated starts and reconciles Hub-authoritative status without ever
   * auto-restarting capture.
   */
  onVoicePageMounted(): void {
    this.pageMounted = true;
    this.offPageFenced = false;
    void this.fetchStatus();
  }

  /**
   * Called when navigating away from `/voice` (unmount).
   * Immediately halts local playback reporting, fences subsequent off-page
   * turns (including in-flight turns), and requests server Stop without
   * changing the global microphone or ending the voice session.
   */
  onVoicePageUnmounted(): void {
    this.pageMounted = false;
    const wasActive = this.status.active || this.stopUnconfirmed;
    this.localReportingStopped = true;
    this.offPageFenced = true;
    if (this.starting) {
      this.stopAfterStart = true;
      this.localStopRequested = true;
      this.notify();
      return;
    }
    if (!wasActive) {
      this.notify();
      return;
    }
    this.localStopRequested = true;
    this.notify();
    void this.stopLog();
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
    const seq = ++this.requestSeq;
    this.loadingStatus = true;
    this.notify();
    try {
      const res = await apiFetch(`${BASE_PATH}/status`, {
        method: 'GET',
        cache: 'no-store',
        authErrors: 'caller',
      });
      if (seq !== this.requestSeq) return null;
      if (res.status === 401 || res.status === 403) {
        this.wipeInMemory('account_teardown', false);
        return null;
      }
      if (!res.ok) {
        this.error = await extractApiError(res, 'Could not check debug transcript status.');
        return null;
      }
      const next = (await res.json()) as VoiceDebugTranscriptStatus;
      this.applyHubStatus(next);
      return next;
    } catch {
      if (seq !== this.requestSeq) return null;
      // Preserve existing authoritative state (especially persistent stopUnconfirmed)
      // when offline; do not fabricate or dismiss warnings.
      return null;
    } finally {
      if (seq === this.requestSeq) {
        this.loadingStatus = false;
        this.notify();
      }
    }
  }

  async startLog(): Promise<boolean> {
    if (this.starting) return false;
    this.starting = true;
    this.stopAfterStart = false;
    this.error = null;
    this.clearedReason = null;
    this.notify();
    let shouldTriggerStopAfterStart = false;
    try {
      const res = await apiFetch(`${BASE_PATH}/start`, {
        method: 'POST',
        cache: 'no-store',
        authErrors: 'caller',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({}),
      });
      if (!res.ok) {
        this.stopAfterStart = false;
        this.localStopRequested = false;
        const fallback =
          res.status === 503
            ? 'Could not start transcript log: server storage encryption is unavailable.'
            : 'Could not start transcript log. Try again.';
        this.error = await extractApiError(res, fallback);
        return false;
      }
      const next = (await res.json()) as VoiceDebugTranscriptStatus;
      shouldTriggerStopAfterStart = this.stopAfterStart || !this.pageMounted;
      this.stopAfterStart = false;
      if (shouldTriggerStopAfterStart) {
        this.localReportingStopped = true;
        this.offPageFenced = true;
        this.localStopRequested = true;
        this.hubStopConfirmed = false;
        this.applyHubStatus(next);
        this.broadcast({
          type: 'status_changed',
          active: next.active,
          logSessionId: next.log_session_id,
          stoppedAt: next.stopped_at,
          stopUnconfirmed: this.stopUnconfirmed,
          senderId: this.senderId,
        });
        return false;
      }
      this.localReportingStopped = false;
      this.localStopRequested = false;
      this.hubStopConfirmed = false;
      this.stopUnconfirmed = false;
      this.offPageFenced = false;
      this.applyHubStatus(next);
      this.broadcast({
        type: 'status_changed',
        active: next.active,
        logSessionId: next.log_session_id,
        stoppedAt: next.stopped_at,
        stopUnconfirmed: false,
        senderId: this.senderId,
      });
      return true;
    } catch {
      this.stopAfterStart = false;
      this.localStopRequested = false;
      this.error = 'Connection failed. Could not start transcript log. Try again.';
      return false;
    } finally {
      this.starting = false;
      this.notify();
      if (shouldTriggerStopAfterStart) {
        void this.stopLog();
      }
    }
  }

  async stopLog(): Promise<boolean> {
    // Immediately halt local browser playback-status reporting before network round-trip.
    this.localReportingStopped = true;
    this.localStopRequested = true;
    if (this.stopping) return false;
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
      if (!res.ok) {
        this.stopUnconfirmed = true;
        this.hubStopConfirmed = false;
        this.error = await extractApiError(
          res,
          'Local reporting stopped, but server stop is not yet confirmed.'
        );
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
      this.localStopRequested = false;
      this.stopUnconfirmed = false;
      this.hubStopConfirmed = true;
      this.applyHubStatus(next);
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
      this.stopUnconfirmed = true;
      this.hubStopConfirmed = false;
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
      this.stopping = false;
      this.notify();
    }
  }

  async loadEntries(): Promise<readonly VoiceDebugTranscriptEntry[] | null> {
    this.loadingEntries = true;
    this.error = null;
    this.notify();
    try {
      const res = await apiFetch(`${BASE_PATH}/entries`, {
        method: 'GET',
        cache: 'no-store',
        authErrors: 'caller',
      });
      if (res.status === 404 || res.status === 410) {
        this.wipeInMemory('expired', false);
        return [];
      }
      if (res.status === 401 || res.status === 403) {
        this.wipeInMemory('account_teardown', false);
        return null;
      }
      if (!res.ok) {
        this.error = await extractApiError(res, 'Could not load debug transcript entries.');
        return null;
      }
      const data = (await res.json()) as VoiceDebugTranscriptEntriesResponse;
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
      this.error = 'Connection failed. Could not load debug transcript entries.';
      return null;
    } finally {
      this.loadingEntries = false;
      this.notify();
    }
  }

  async deleteLog(sessionId?: string | null): Promise<boolean> {
    if (this.deleting) return false;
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
      if (!res.ok) {
        this.error = await extractApiError(
          res,
          'Could not delete debug transcript log. Try again.'
        );
        return false;
      }
      const body = (await res.json()) as VoiceDebugTranscriptDeleteResponse;
      if (!body.deleted) {
        this.error = 'Server did not confirm deletion of the debug transcript log.';
        return false;
      }
      this.wipeInMemory('deleted', true);
      return true;
    } catch {
      this.error = 'Connection failed. Could not delete debug transcript log. Try again.';
      return false;
    } finally {
      this.deleting = false;
      this.notify();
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
        this.error = await extractApiError(
          res,
          'Could not export selected entries. Nothing was exported.'
        );
        return null;
      }
      const payload = (await res.json()) as VoiceDebugTranscriptExportPayload;
      return payload;
    } catch {
      this.error = 'Connection failed. Nothing was exported.';
      return null;
    } finally {
      this.exporting = false;
      this.notify();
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
    if (typeof window !== 'undefined' && typeof window.removeEventListener === 'function') {
      window.removeEventListener(ACCOUNT_TEARDOWN_EVENT, this.onAccountTeardownEvent);
    }
    this.listeners.clear();
  }

  private applyHubStatus(next: VoiceDebugTranscriptStatus): void {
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
      return;
    }

    this.status = {
      ...next,
      capture_expires_at: captureExpiresAt,
      expires_at: expiresAt,
    };
    this.statusLoaded = true;
    this.clearedReason = null;

    if (!next.active) {
      this.localStopRequested = false;
      this.stopUnconfirmed = false;
      if (next.stopped_at) {
        this.hubStopConfirmed = true;
        this.localReportingStopped = true;
      }
    } else if (this.localStopRequested && !this.hubStopConfirmed) {
      // Server still reports active after a local stop request: keep
      // persistent Stop unconfirmed · Retry stop visible.
      this.stopUnconfirmed = true;
    } else if (!this.offPageFenced) {
      this.localReportingStopped = false;
      this.hubStopConfirmed = false;
      this.stopUnconfirmed = false;
    }

    this.scheduleTimers();
  }

  private wipeInMemory(
    reason: Exclude<VoiceDebugClearedReason, null>,
    shouldBroadcast: boolean
  ): void {
    this.clearTimers();
    this.entries = [];
    this.status = { ...DEFAULT_VOICE_DEBUG_STATUS };
    this.statusLoaded = true;
    this.localReportingStopped = true;
    this.localStopRequested = false;
    this.hubStopConfirmed = false;
    this.stopUnconfirmed = false;
    this.offPageFenced = false;
    this.stopAfterStart = false;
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
            this.localReportingStopped = true;
            this.stopUnconfirmed = false;
            this.hubStopConfirmed = true;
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
