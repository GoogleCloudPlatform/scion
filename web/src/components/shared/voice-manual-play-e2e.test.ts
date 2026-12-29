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
 * Offline synthetic end-to-end integration tests for proactive manual Play
 * (`ptone/scion#13151` Slice 2b):
 *
 *   Real `<scion-voice-updates-panel>`
 *     -> Real `VoiceManualPlayTracker` (`voice-manual-play.ts`)
 *     -> Real `VoiceController` (`getManualPlayBinding()` + `subscribe()`)
 *     -> Real `VoiceProactiveStore` (SSE wake routing)
 *     -> Local `SyntheticVoiceHub` (HTTP `/api/v1/voice/updates/{id}/action`,
 *        SSE `update_changed` / `play_refused`, WS `playback.start` / PCM16
 *        frames / `playback.end` / `playback.ack(completed)` -> `spoken`).
 *
 * Zero real providers, zero real network sends.
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  FrameFlags,
  FrameKind,
  VOICE_PROTOCOL_VERSION,
  defaultAudioFormat,
  encodeAudioFrame,
  type AudioFormat,
  type PlaybackAckMessage,
} from '../../client/voice-protocol.js';
import type {
  VoiceAudioCaptureSession,
  VoiceAudioEngine,
  VoicePlaybackFrameOptions,
  VoicePlaybackRenderedMeta,
} from '../../client/voice-audio.js';
import { VoiceContinuityStorage } from '../../client/voice-continuity-storage.js';
import { VoiceController } from '../../client/voice-controller.js';
import {
  BUSY_LOCAL_PLAYBACK_FEEDBACK,
  BUSY_NEUTRAL_FEEDBACK,
} from '../../client/voice-manual-play.js';
import { stateManager } from '../../client/state.js';
import {
  resetVoiceProactiveStoreForTests,
  VoiceProactiveStore,
  type PostUpdateActionRequest,
  type PutDevicePermissionRequest,
  type PutProactivePreferencesRequest,
  type VoiceDevicePermission,
  type VoiceProactivePreferences,
  type VoiceProactiveUpdate,
  type VoiceProactiveWakeDetail,
} from '../../client/voice-proactive.js';
import './voice-updates-panel.js';
import type { ScionVoiceUpdatesPanel } from './voice-updates-panel.js';

const NOW = '2026-12-28T18:50:00Z';

function makeNonzeroPcm(byteLen = 960): Uint8Array {
  const buf = new Uint8Array(byteLen);
  for (let i = 0; i < byteLen; i += 2) {
    buf[i] = 0x00;
    buf[i + 1] = 0x10;
  }
  return buf;
}

class MemoryStorage implements Storage {
  private readonly map = new Map<string, string>();
  get length(): number {
    return this.map.size;
  }
  clear(): void {
    this.map.clear();
  }
  getItem(key: string): string | null {
    return this.map.get(key) ?? null;
  }
  key(index: number): string | null {
    return [...this.map.keys()][index] ?? null;
  }
  removeItem(key: string): void {
    this.map.delete(key);
  }
  setItem(key: string, value: string): void {
    this.map.set(key, value);
  }
}

class SyntheticAudioEngine implements VoiceAudioEngine {
  enqueuedFrames: Array<{ generation: number; seq: number }> = [];
  flushedMinGenerations: number[] = [];
  private pendingRender: Array<() => void> = [];
  autoRender = true;
  disposed = false;

  acquireMicrophone(): Promise<MediaStream> {
    return Promise.reject(new Error('microphone capture is not used in offline manual-Play tests'));
  }
  stopMediaStream(_stream: MediaStream | null | undefined): void {
    // No-op.
  }
  startCapture(
    _stream: MediaStream,
    _format: AudioFormat,
    _onPcm: (pcm: Uint8Array) => void
  ): Promise<VoiceAudioCaptureSession> {
    return Promise.reject(new Error('capture is not used in offline manual-Play tests'));
  }
  enqueuePlaybackFrame(
    generation: number,
    seq: number,
    _pcm: Uint8Array,
    _format: AudioFormat,
    onRendered: (
      generation: number,
      seq: number,
      queueDepth?: number,
      meta?: VoicePlaybackRenderedMeta
    ) => void,
    options?: VoicePlaybackFrameOptions
  ): Promise<void> {
    this.enqueuedFrames.push({ generation, seq });
    const fire = (): void => {
      onRendered(generation, seq, 0, {
        consumed: true,
        nonzero: true,
        isCue: Boolean(options?.isCue),
      });
    };
    if (this.autoRender) {
      queueMicrotask(fire);
    } else {
      this.pendingRender.push(fire);
    }
    return Promise.resolve();
  }
  flushPendingRenders(): void {
    const queue = this.pendingRender.splice(0);
    for (const fn of queue) fn();
  }
  flushPlayback(minGeneration: number): void {
    this.flushedMinGenerations.push(minGeneration);
  }
  dispose(): void {
    this.disposed = true;
  }
}

class SyntheticWebSocket {
  static readonly OPEN = 1;
  static readonly CLOSED = 3;
  binaryType: BinaryType = 'arraybuffer';
  readyState = SyntheticWebSocket.OPEN;
  protocols: string[] = [];
  sentJson: Array<Record<string, unknown>> = [];
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;
  private readonly onClientJson: (msg: Record<string, unknown>) => void;
  private readonly onSocketClosed?: () => void;

  constructor(onClientJson: (msg: Record<string, unknown>) => void, onSocketClosed?: () => void) {
    this.onClientJson = onClientJson;
    this.onSocketClosed = onSocketClosed;
  }

  send(data: string | ArrayBuffer): void {
    if (typeof data === 'string') {
      try {
        const parsed = JSON.parse(data) as Record<string, unknown>;
        this.sentJson.push(parsed);
        this.onClientJson(parsed);
      } catch {
        // Ignore non-JSON.
      }
    }
  }

  close(code = 1000, reason = ''): void {
    this.readyState = SyntheticWebSocket.CLOSED;
    this.onSocketClosed?.();
    this.onclose?.({ code, reason } as CloseEvent);
  }

  receiveJson(obj: Record<string, unknown>): void {
    this.onmessage?.({ data: JSON.stringify(obj) } as MessageEvent);
  }

  receiveBinary(buf: ArrayBuffer): void {
    this.onmessage?.({ data: buf } as MessageEvent);
  }
}

interface HubTabSession {
  readonly label: string;
  readonly installationId: string;
  readonly deviceId: string;
  sessionId: string;
  epoch: number;
  playbackOwner: boolean;
  leaseGeneration: number;
  socket: SyntheticWebSocket | null;
  connected: boolean;
}

interface PendingManualWake {
  readonly updateId: string;
  readonly committedRevision: number;
  readonly request: PostUpdateActionRequest;
}

type SynthMode =
  | { kind: 'ok' }
  | { kind: 'synth_failed'; order: 'sse_first' | 'ws_first' }
  | { kind: 'verify_rejected'; order: 'sse_first' | 'ws_first' }
  | { kind: 'disable_during_synth' };

function makeUpdate(over: Partial<VoiceProactiveUpdate> = {}): VoiceProactiveUpdate {
  return {
    id: 'upd-card-1',
    owner_user_id: 'user-1',
    source_key: 'message:msg-1',
    source_message_id: 'msg-1',
    source_conversation_id: 'dm:agent:agent-build:user:user-1',
    project_id: 'proj-atlas',
    sender_agent_id: 'agent-build',
    sender_agent_slug: 'Build',
    project_slug: 'Atlas',
    category: 'blocker',
    topic_revision: 1,
    topic_state: 'open',
    summary: 'The release is blocked on a failing integration test.',
    delivery_status: 'card_only',
    seen_at: NOW,
    snooze_next_session: false,
    claimed_lease_gen: 0,
    attempt_state: 'none',
    cursor_seq: 10,
    revision: 1,
    created_at: NOW,
    updated_at: NOW,
    expires_at: '2027-01-04T18:50:00Z',
    ...over,
  };
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  });
}

/**
 * Local synthetic Hub modeling Slice 1 (`pkg/hub/voice/proactive_http.go` +
 * `proactive_scheduler.go`) over in-memory HTTP, SSE (`stateManager`), and WS.
 */
class SyntheticVoiceHub {
  prefs: VoiceProactivePreferences;
  devices = new Map<string, VoiceDevicePermission>();
  updates: VoiceProactiveUpdate[];
  cursorSeq = 20;

  tabs = new Map<string, HubTabSession>();
  leaseGeneration = 1;
  playbackGenSeq = 1;
  playbackIdSeq = 1;
  captionSeq = 1;

  autoRunManualWake = true;
  nextSynthMode: SynthMode = { kind: 'ok' };
  pendingWakes: PendingManualWake[] = [];

  actionPostRequests: Array<{ id: string; body: PostUpdateActionRequest }> = [];
  updateListFetchCount = 0;
  prefsPutRequests: PutProactivePreferencesRequest[] = [];
  devicePutRequests: Array<{ installationId: string; body: PutDevicePermissionRequest }> = [];
  receivedAcks: PlaybackAckMessage[] = [];
  playbackStarts: Array<{ tab: string; kind: string; updateId: string; playbackId: string }> = [];

  private activePlaybackById = new Map<
    string,
    { updateId: string; tabDeviceId: string; generation: number }
  >();
  private heldActionPosts: Array<{
    id: string;
    body: PostUpdateActionRequest;
    resolve: () => void;
  }> = [];
  private holdNextActionCount = 0;

  constructor(opts?: {
    prefs?: Partial<VoiceProactivePreferences>;
    updates?: VoiceProactiveUpdate[];
  }) {
    this.prefs = {
      owner_user_id: 'user-1',
      enabled: true,
      delivery_mode: 'cards_only',
      allowed_project_ids: ['proj-atlas'],
      project_scope: 'selected',
      allowed_agent_ids: [],
      agent_scope: 'all_in_projects',
      muted_agent_ids: [],
      allowed_categories: ['blocker', 'completion', 'decision'],
      quiet_hours_enabled: false,
      quiet_start_minute: null,
      quiet_end_minute: null,
      quiet_timezone: 'UTC',
      revision: 1,
      updated_at: NOW,
      timezone_verified: true,
      ...opts?.prefs,
    };
    this.updates = opts?.updates ? [...opts.updates] : [makeUpdate()];
  }

  getOrCreateDevice(installationId: string): VoiceDevicePermission {
    let dev = this.devices.get(installationId);
    if (!dev) {
      dev = {
        owner_user_id: 'user-1',
        installation_id: installationId,
        device_label: 'This device',
        allow_announcements: false,
        muted: false,
        revision: 1,
        updated_at: NOW,
      };
      this.devices.set(installationId, dev);
    }
    return dev;
  }

  holdNextActionPosts(count = 1): void {
    this.holdNextActionCount += count;
  }

  get heldActionPostCount(): number {
    return this.heldActionPosts.length;
  }

  releaseHeldActionPost(index = 0): void {
    const [entry] = this.heldActionPosts.splice(index, 1);
    entry?.resolve();
  }

  emitSseWake(detail: VoiceProactiveWakeDetail): void {
    stateManager.dispatchEvent(
      new CustomEvent('voice-proactive-wake', {
        detail: { data: detail },
      })
    );
  }

  createWsFactory(
    label: string,
    installationId: string,
    deviceId: string,
    opts?: { playbackOwner?: boolean; sessionId?: string }
  ): (url: string, protocols: string[]) => WebSocket {
    const session: HubTabSession = {
      label,
      installationId,
      deviceId,
      sessionId: opts?.sessionId ?? `vs_${label}_1`,
      epoch: 0,
      playbackOwner: opts?.playbackOwner ?? true,
      leaseGeneration: this.leaseGeneration,
      socket: null,
      connected: false,
    };
    this.tabs.set(deviceId, session);

    return (_url: string, protocols: string[]): WebSocket => {
      const sock = new SyntheticWebSocket(
        (msg) => {
          this.handleClientWsMessage(session, msg);
        },
        () => {
          if (session.socket === sock) {
            session.connected = false;
          }
        }
      );
      sock.protocols = [...protocols];
      session.socket = sock;
      session.epoch += 1;
      session.connected = true;
      session.leaseGeneration = this.leaseGeneration;

      queueMicrotask(() => {
        if (sock.readyState !== SyntheticWebSocket.OPEN) return;
        sock.onopen?.(new Event('open'));
        sock.receiveJson({
          v: 1,
          type: 'session.ready',
          session_id: session.sessionId,
          epoch: session.epoch,
          audio: defaultAudioFormat(),
          credit_window_frames: 12,
          idle_timeout_ms: 60000,
          pending_count: 0,
          reconciled: true,
          capabilities: ['spoken_confirm_v1', 'continuity', 'proactive'],
          continuation_id: `vc_${installationId}`,
          playback_owner: session.playbackOwner,
          playback_lease_generation: session.leaseGeneration,
        });
      });

      return sock as unknown as WebSocket;
    };
  }

  transferLease(newOwnerDeviceId: string): void {
    this.leaseGeneration += 1;
    for (const tab of this.tabs.values()) {
      tab.playbackOwner = tab.deviceId === newOwnerDeviceId;
      tab.leaseGeneration = this.leaseGeneration;
      if (tab.connected && tab.socket?.readyState === SyntheticWebSocket.OPEN) {
        tab.socket.receiveJson({
          v: 1,
          type: 'playback.lease',
          epoch: tab.epoch,
          owner: tab.playbackOwner,
          generation: tab.leaseGeneration,
        });
      }
    }
  }

  reconnectTabWithNewEpoch(deviceId: string): void {
    const tab = this.tabs.get(deviceId);
    if (!tab || !tab.socket) return;
    tab.epoch += 1;
    tab.socket.receiveJson({
      v: 1,
      type: 'session.ready',
      session_id: tab.sessionId,
      epoch: tab.epoch,
      audio: defaultAudioFormat(),
      credit_window_frames: 12,
      idle_timeout_ms: 60000,
      pending_count: 0,
      reconciled: true,
      capabilities: ['spoken_confirm_v1', 'continuity_v1', 'proactive'],
      continuation_id: `vc_${tab.installationId}`,
      playback_owner: tab.playbackOwner,
      playback_lease_generation: tab.leaseGeneration,
    });
  }

  private handleClientWsMessage(session: HubTabSession, msg: Record<string, unknown>): void {
    if (msg.type === 'playback.ack') {
      const ack = msg as unknown as PlaybackAckMessage;
      this.receivedAcks.push(ack);
      const active = this.activePlaybackById.get(ack.playback_id);
      if (!active) return;
      if (ack.status === 'completed' || ack.status === 'interrupted') {
        this.activePlaybackById.delete(ack.playback_id);
        this.settleUpdate(active.updateId, ack.status === 'completed' ? 'spoken' : 'interrupted');
      }
    }
  }

  private settleUpdate(updateId: string, status: 'spoken' | 'interrupted'): void {
    const idx = this.updates.findIndex((u) => u.id === updateId);
    if (idx === -1) return;
    const prev = this.updates[idx];
    const next: VoiceProactiveUpdate = {
      ...prev,
      delivery_status: status,
      attempt_state: status === 'spoken' ? 'completed' : 'interrupted',
      revision: prev.revision + 1,
      cursor_seq: ++this.cursorSeq,
      updated_at: NOW,
    };
    this.updates[idx] = next;
    this.emitSseWake({ kind: 'update_changed', cursor_seq: next.cursor_seq });
  }

  private emitPlayRefused(wake: PendingManualWake, reason: string): void {
    this.emitSseWake({
      kind: 'update_changed',
      action: 'play_refused',
      update_id: wake.updateId,
      revision: wake.committedRevision,
      reason,
      installation_id: wake.request.installation_id,
      device_id: wake.request.device_id,
      session_id: wake.request.session_id,
      session_epoch: wake.request.session_epoch,
      lease_generation: wake.request.lease_generation,
      cursor_seq: this.cursorSeq,
    });
  }

  private emitDisplayOnlyAudioUnavailable(tab: HubTabSession, expectedEpoch: number): void {
    if (!tab.connected || tab.epoch !== expectedEpoch || !tab.socket) return;
    const seq = this.captionSeq++;
    tab.socket.receiveJson({
      v: 1,
      type: 'caption.update',
      epoch: expectedEpoch,
      span_id: `cap_unavail_${seq}`,
      speaker: 'assistant',
      text: 'Audio unavailable.',
      final: true,
      interrupted: false,
      seq,
    });
  }

  /**
   * Executes the next queued Hub `PlayPendingManual` wake against live Hub
   * state (`prefs`, `device`, strict 5-tuple tab binding, and `nextSynthMode`).
   */
  runPendingManualPlay(): boolean {
    const wake = this.pendingWakes.shift();
    if (!wake) return false;
    const req = wake.request;

    // 1. Account enabled check before synthesis.
    if (!this.prefs.enabled) {
      this.emitPlayRefused(wake, 'account_disabled');
      return true;
    }

    // 2. Device mute check (never unmutes).
    const dev = req.installation_id ? this.getOrCreateDevice(req.installation_id) : null;
    if (dev?.muted) {
      this.emitPlayRefused(wake, 'device_muted');
      return true;
    }

    // 3. Strict 5-tuple binding & lease ownership verification.
    const tab = req.device_id ? this.tabs.get(req.device_id) : undefined;
    if (!tab || !tab.connected || !tab.socket) {
      this.emitPlayRefused(wake, 'not_connected');
      return true;
    }
    if (
      tab.installationId !== req.installation_id ||
      tab.sessionId !== req.session_id ||
      tab.epoch !== req.session_epoch
    ) {
      this.emitPlayRefused(wake, 'not_connected');
      return true;
    }
    if (!tab.playbackOwner || tab.leaseGeneration !== req.lease_generation) {
      this.emitPlayRefused(wake, 'lease_not_owner');
      return true;
    }

    // 4. Verify update exists and revision matches committed revision.
    const idx = this.updates.findIndex((u) => u.id === wake.updateId);
    if (idx === -1 || this.updates[idx].revision !== wake.committedRevision) {
      this.emitPlayRefused(wake, 'not_claimable');
      return true;
    }

    // 5. Synthesis step (Note: prefs.muted_agent_ids is intentionally NOT checked
    //    for explicit manual Play, and is never mutated).
    const mode = this.nextSynthMode;
    this.nextSynthMode = { kind: 'ok' };

    if (mode.kind === 'disable_during_synth') {
      // Account disabled while synthesis was in progress: pre-claim recheck
      // aborts before claim and before any WS audio frames are sent.
      this.prefs = { ...this.prefs, enabled: false, revision: this.prefs.revision + 1 };
      this.emitPlayRefused(wake, 'account_disabled');
      return true;
    }

    if (mode.kind === 'synth_failed' || mode.kind === 'verify_rejected') {
      // Eligible speech failure: no claim, no status mutation to spoken;
      // emit play_refused + epoch-fenced display-only "Audio unavailable.".
      if (mode.order === 'sse_first') {
        this.emitPlayRefused(wake, mode.kind);
        this.emitDisplayOnlyAudioUnavailable(tab, tab.epoch);
      } else {
        this.emitDisplayOnlyAudioUnavailable(tab, tab.epoch);
        this.emitPlayRefused(wake, mode.kind);
      }
      return true;
    }

    // 6. Atomic ClaimForManualSpeech (claiming) -> SSE update_changed.
    const claimed: VoiceProactiveUpdate = {
      ...this.updates[idx],
      delivery_status: 'claiming',
      attempt_state: 'started',
      claimed_lease_gen: tab.leaseGeneration,
      revision: this.updates[idx].revision + 1,
      cursor_seq: ++this.cursorSeq,
      updated_at: NOW,
    };
    this.updates[idx] = claimed;
    this.emitSseWake({ kind: 'update_changed', cursor_seq: claimed.cursor_seq });

    // 7. Emit WS playback.start(kind: 'proactive_update'), PCM16 frames, playback.end.
    const generation = this.playbackGenSeq++;
    const playbackId = `pb_proactive_${this.playbackIdSeq++}`;
    this.activePlaybackById.set(playbackId, {
      updateId: wake.updateId,
      tabDeviceId: tab.deviceId,
      generation,
    });
    this.playbackStarts.push({
      tab: tab.label,
      kind: 'proactive_update',
      updateId: wake.updateId,
      playbackId,
    });

    tab.socket.receiveJson({
      v: 1,
      type: 'playback.start',
      epoch: tab.epoch,
      playback_id: playbackId,
      stream_id: 1,
      generation,
      message_ids: [wake.updateId],
      kind: 'proactive_update',
      audio: defaultAudioFormat(),
      total_frames: 2,
      start_seq: 0,
    });
    for (let seq = 0; seq < 2; seq++) {
      tab.socket.receiveBinary(
        encodeAudioFrame({
          version: VOICE_PROTOCOL_VERSION,
          kind: FrameKind.Playback,
          flags: FrameFlags.None,
          streamId: 1,
          epoch: tab.epoch,
          generation,
          sequence: seq,
          payload: makeNonzeroPcm(),
        })
      );
    }
    tab.socket.receiveJson({
      v: 1,
      type: 'playback.end',
      epoch: tab.epoch,
      playback_id: playbackId,
      generation,
      reason: 'generated',
      last_sent_seq: 1,
    });
    return true;
  }

  readonly fetch = async (input: string | URL | Request, init?: RequestInit): Promise<Response> => {
    const rawUrl =
      typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
    const url = new URL(rawUrl, 'http://localhost:8080');
    const path = url.pathname;
    const method = (init?.method ?? 'GET').toUpperCase();

    if (path === '/api/v1/voice/continuity' && method === 'GET') {
      const headers = new Headers(init?.headers);
      const reqDeviceId = headers.get('X-Voice-Device-ID') ?? '';
      const tab = this.tabs.get(reqDeviceId);
      const owner = Boolean(tab?.playbackOwner);
      return jsonResponse({
        degraded: false,
        verified: true,
        playback_lease: {
          owner,
          active_elsewhere: !owner && this.tabs.size > 1,
          generation: this.leaseGeneration,
        },
      });
    }

    if (path === '/api/v1/voice/proactive/preferences') {
      if (method === 'GET') {
        return jsonResponse(this.prefs);
      }
      if (method === 'PUT') {
        const rawBody = typeof init?.body === 'string' ? init.body : '{}';
        const body = JSON.parse(rawBody) as PutProactivePreferencesRequest;
        this.prefsPutRequests.push(body);
        this.prefs = {
          ...this.prefs,
          ...body,
          revision: this.prefs.revision + 1,
          updated_at: NOW,
        };
        return jsonResponse(this.prefs);
      }
    }

    const devMatch = /^\/api\/v1\/voice\/proactive\/devices\/([^/]+)$/.exec(path);
    if (devMatch) {
      const installationId = decodeURIComponent(devMatch[1]);
      if (method === 'GET') {
        return jsonResponse(this.getOrCreateDevice(installationId));
      }
      if (method === 'PUT') {
        const rawBody = typeof init?.body === 'string' ? init.body : '{}';
        const body = JSON.parse(rawBody) as PutDevicePermissionRequest;
        this.devicePutRequests.push({ installationId, body });
        const prev = this.getOrCreateDevice(installationId);
        const saved: VoiceDevicePermission = {
          ...prev,
          ...body,
          revision: prev.revision + 1,
          updated_at: NOW,
        };
        this.devices.set(installationId, saved);
        return jsonResponse(saved);
      }
    }

    if (path === '/api/v1/voice/updates' && method === 'GET') {
      this.updateListFetchCount += 1;
      const cursor = Number(url.searchParams.get('cursor') ?? '0');
      const includeArchived = url.searchParams.get('include_archived') === 'true';
      const filtered = this.updates
        .filter((u) => {
          if (cursor > 0 && u.cursor_seq <= cursor) return false;
          if (
            !includeArchived &&
            (u.delivery_status === 'dismissed' ||
              u.delivery_status === 'resolved' ||
              u.delivery_status === 'superseded' ||
              u.delivery_status === 'expired')
          ) {
            return false;
          }
          return true;
        })
        .sort((a, b) => a.cursor_seq - b.cursor_seq);
      const nextCursor = filtered.reduce((m, u) => Math.max(m, u.cursor_seq), cursor);
      return jsonResponse({
        updates: filtered,
        next_cursor: nextCursor,
        server_time: NOW,
        unread_pending_count: filtered.filter(
          (u) =>
            !u.seen_at &&
            (u.delivery_status === 'pending' ||
              u.delivery_status === 'card_only' ||
              u.delivery_status === 'catch_up')
        ).length,
      });
    }

    const actionMatch = /^\/api\/v1\/voice\/updates\/([^/]+)\/action$/.exec(path);
    if (actionMatch && method === 'POST') {
      const id = decodeURIComponent(actionMatch[1]);
      const rawBody = typeof init?.body === 'string' ? init.body : '{}';
      const body = JSON.parse(rawBody) as PostUpdateActionRequest;
      this.actionPostRequests.push({ id, body });

      if (this.holdNextActionCount > 0) {
        this.holdNextActionCount -= 1;
        await new Promise<void>((resolve) => {
          this.heldActionPosts.push({ id, body, resolve });
        });
      }

      const idx = this.updates.findIndex((u) => u.id === id);
      if (idx === -1) {
        return jsonResponse({ error: { code: 'not_found', message: 'not found' } }, 404);
      }
      const existing = this.updates[idx];
      if (body.expected_revision !== existing.revision) {
        return jsonResponse(
          { error: { code: 'revision_conflict', message: 'stale revision' } },
          409
        );
      }

      const next: VoiceProactiveUpdate = {
        ...existing,
        revision: existing.revision + 1,
        cursor_seq: ++this.cursorSeq,
        updated_at: NOW,
      };
      if (body.action === 'play') {
        // HTTP 200 on manual Play never mutates delivery_status to spoken.
        next.acted_on_at = NOW;
        this.updates[idx] = next;
        const wake: PendingManualWake = {
          updateId: id,
          committedRevision: next.revision,
          request: body,
        };
        this.pendingWakes.push(wake);
        if (this.autoRunManualWake) {
          queueMicrotask(() => {
            this.runPendingManualPlay();
          });
        }
        return jsonResponse({ update: next });
      }

      this.updates[idx] = next;
      return jsonResponse({ update: next });
    }

    return jsonResponse({});
  };
}

interface MountedTab {
  readonly label: string;
  readonly installationId: string;
  readonly deviceId: string;
  readonly controller: VoiceController;
  readonly audio: SyntheticAudioEngine;
  readonly store: VoiceProactiveStore;
  readonly panel: ScionVoiceUpdatesPanel;
}

describe('Proactive Manual Play — Offline Synthetic End-to-End Integration', () => {
  const mountedTabs: MountedTab[] = [];

  beforeEach(() => {
    resetVoiceProactiveStoreForTests();
  });

  afterEach(() => {
    while (mountedTabs.length > 0) {
      const tab = mountedTabs.pop()!;
      tab.panel.remove();
      tab.store.dispose();
      tab.controller.destroyForTests();
    }
    resetVoiceProactiveStoreForTests();
    vi.unstubAllGlobals();
  });

  async function mountTab(
    hub: SyntheticVoiceHub,
    opts: {
      label: string;
      sharedLocalStorage: MemoryStorage;
      playbackOwner?: boolean;
      timeoutMs?: number;
      autoRenderAudio?: boolean;
    }
  ): Promise<MountedTab> {
    const tabSessionStorage = new MemoryStorage();
    const continuityStorage = new VoiceContinuityStorage({
      localStorage: opts.sharedLocalStorage,
      sessionStorage: tabSessionStorage,
      channel: null,
    });
    const installationId = continuityStorage.getInstallationId();
    const deviceId = continuityStorage.getDeviceId();

    const audio = new SyntheticAudioEngine();
    if (opts.autoRenderAudio === false) {
      audio.autoRender = false;
    }

    const store = new VoiceProactiveStore({
      storage: opts.sharedLocalStorage,
      channel: null,
      setSinkIdSupported: false,
      attachLiveListeners: true,
    });

    const controller = new VoiceController({
      audioEngine: audio,
      continuityStorage,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: hub.createWsFactory(opts.label, installationId, deviceId, {
          ...(opts.playbackOwner !== undefined ? { playbackOwner: opts.playbackOwner } : {}),
        }),
      },
    });
    void controller.connect();
    await vi.waitFor(() => {
      expect(controller.getManualPlayBinding().connected).toBe(true);
    });

    await store.hydrateDevicePermission();

    const panel = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
    panel.store = store;
    panel.manualPlayController = controller;
    if (opts.timeoutMs !== undefined) {
      panel.manualPlayTimeoutMs = opts.timeoutMs;
    }
    document.body.appendChild(panel);
    await vi.waitFor(() => {
      expect(panel.renderRoot.querySelectorAll('[data-update-card]').length).toBeGreaterThan(0);
    });

    const tab: MountedTab = {
      label: opts.label,
      installationId,
      deviceId,
      controller,
      audio,
      store,
      panel,
    };
    mountedTabs.push(tab);
    return tab;
  }

  function playButton(panel: ScionVoiceUpdatesPanel, updateId: string): HTMLButtonElement {
    const btn = panel.renderRoot.querySelector<HTMLButtonElement>(
      `[data-action-play="${updateId}"]`
    );
    if (!btn) throw new Error(`Play button not found for ${updateId}`);
    return btn;
  }

  function statusBadgeText(panel: ScionVoiceUpdatesPanel, updateId: string): string {
    const badge = panel.renderRoot.querySelector(
      `[data-update-card="${updateId}"] [data-update-status-badge]`
    );
    return badge?.textContent?.trim() ?? '';
  }

  function playNoticeText(panel: ScionVoiceUpdatesPanel, updateId: string): string | null {
    const el = panel.renderRoot.querySelector(`[data-play-notice="${updateId}"]`);
    return el ? (el.textContent?.trim() ?? '') : null;
  }

  it('1. card_only and catch_up play once via real VoiceController -> Hub -> WS -> playback.ack(completed) -> Played (no digest hijack, no announce enable, no dismiss)', async () => {
    const cardOnly = makeUpdate({
      id: 'upd-card-only',
      delivery_status: 'card_only',
      cursor_seq: 10,
      revision: 1,
    });
    const catchUp = makeUpdate({
      id: 'upd-catch-up',
      delivery_status: 'catch_up',
      category: 'completion',
      summary: 'Nightly build finished cleanly.',
      cursor_seq: 11,
      revision: 1,
    });
    const hub = new SyntheticVoiceHub({ updates: [cardOnly, catchUp] });
    vi.stubGlobal('fetch', hub.fetch);

    const sharedStorage = new MemoryStorage();
    const tab = await mountTab(hub, {
      label: 'tabA',
      sharedLocalStorage: sharedStorage,
      autoRenderAudio: false,
    });

    const binding = tab.controller.getManualPlayBinding();

    // --- Play card_only item ---
    playButton(tab.panel, cardOnly.id).click();

    await vi.waitFor(() => {
      expect(hub.playbackStarts).toHaveLength(1);
    });

    // Exact 7-field POST request bound to live VoiceController snapshot.
    expect(hub.actionPostRequests[0]).toEqual({
      id: cardOnly.id,
      body: {
        action: 'play',
        expected_revision: 1,
        installation_id: binding.installationId,
        device_id: binding.deviceId,
        session_id: binding.sessionId,
        session_epoch: binding.sessionEpoch,
        lease_generation: binding.leaseGeneration,
      },
    });

    // Before playback.ack(completed), card is NOT Played; controller tracks proactive update ID cleanly.
    expect(tab.controller.getState().activeProactivePlaybackUpdateIds).toEqual([cardOnly.id]);
    expect(tab.controller.getState().activeReplyPlaybackMessageIds).toEqual([]);
    expect(statusBadgeText(tab.panel, cardOnly.id)).not.toBe('Played');

    // Render PCM16 frames -> real VoiceController emits playback.ack(completed) -> Hub settles to spoken.
    tab.audio.flushPendingRenders();

    await vi.waitFor(() => {
      expect(statusBadgeText(tab.panel, cardOnly.id)).toBe('Played');
    });
    expect(playButton(tab.panel, cardOnly.id).textContent?.trim()).toBe('Play again');
    expect(hub.receivedAcks).toHaveLength(1);
    expect(hub.receivedAcks[0].status).toBe('completed');

    // --- Play catch_up item (no digest hijack) ---
    playButton(tab.panel, catchUp.id).click();
    await vi.waitFor(() => {
      expect(hub.playbackStarts).toHaveLength(2);
    });
    expect(hub.playbackStarts[1].kind).toBe('proactive_update');
    expect(hub.playbackStarts[1].updateId).toBe(catchUp.id);

    tab.audio.flushPendingRenders();
    await vi.waitFor(() => {
      expect(statusBadgeText(tab.panel, catchUp.id)).toBe('Played');
    });
    expect(playButton(tab.panel, catchUp.id).textContent?.trim()).toBe('Play again');

    // No global announce enable, no preference writes, no dismisses.
    expect(hub.prefsPutRequests).toHaveLength(0);
    expect(hub.devicePutRequests).toHaveLength(0);
    expect(hub.getOrCreateDevice(tab.installationId).allow_announcements).toBe(false);
    expect(hub.updates.every((u) => u.delivery_status === 'spoken')).toBe(true);
  });

  it('2. two tabs sharing one installation_id: non-owner tab fails closed with 0 POSTs and holder tab stays uninterrupted', async () => {
    const item = makeUpdate({ id: 'upd-two-tabs', delivery_status: 'card_only', revision: 1 });
    const hub = new SyntheticVoiceHub({ updates: [item] });
    vi.stubGlobal('fetch', hub.fetch);

    const sharedStorage = new MemoryStorage();
    const tabA = await mountTab(hub, {
      label: 'holder',
      sharedLocalStorage: sharedStorage,
      playbackOwner: true,
      autoRenderAudio: false,
    });
    const tabB = await mountTab(hub, {
      label: 'nonOwner',
      sharedLocalStorage: sharedStorage,
      playbackOwner: false,
      autoRenderAudio: false,
    });

    // Both tabs share one installation_id with distinct tab device_ids.
    expect(tabA.installationId).toBe(tabB.installationId);
    expect(tabA.deviceId).not.toBe(tabB.deviceId);
    expect(tabA.controller.getManualPlayBinding().playbackOwner).toBe(true);
    expect(tabB.controller.getManualPlayBinding().playbackOwner).toBe(false);

    // Start playback on holder Tab A (frames held so Tab A is actively playing).
    playButton(tabA.panel, item.id).click();
    await vi.waitFor(() => {
      expect(hub.playbackStarts).toHaveLength(1);
    });
    expect(tabA.controller.getState().activeProactivePlaybackUpdateIds).toEqual([item.id]);
    const flushesBeforeTabBClick = tabA.audio.flushedMinGenerations.length;

    // Non-owner Tab B clicks Play -> fails closed locally, 0 additional POSTs, no "Audio unavailable.".
    playButton(tabB.panel, item.id).click();
    await tabB.panel.updateComplete;

    expect(hub.actionPostRequests).toHaveLength(1);
    expect(playNoticeText(tabB.panel, item.id)).toBe(
      'This tab does not currently control Voice audio. Select Listen here, then try again.'
    );
    expect(playNoticeText(tabB.panel, item.id)).not.toContain('Audio unavailable');

    // Holder Tab A is completely uninterrupted (zero additional flushes) and completes cleanly.
    expect(tabA.audio.flushedMinGenerations).toHaveLength(flushesBeforeTabBClick);
    expect(tabA.controller.getState().playbackActive).toBe(true);
    tabA.audio.flushPendingRenders();
    await vi.waitFor(() => {
      expect(statusBadgeText(tabA.panel, item.id)).toBe('Played');
    });
  });

  it('3. lost lease and reconnect/epoch change between click and wake fail closed (no false Played), then fresh replay succeeds', async () => {
    const item = makeUpdate({ id: 'upd-drift', delivery_status: 'card_only', revision: 1 });
    const hub = new SyntheticVoiceHub({ updates: [item] });
    hub.autoRunManualWake = false;
    vi.stubGlobal('fetch', hub.fetch);

    const sharedStorage = new MemoryStorage();
    const tabA = await mountTab(hub, {
      label: 'tabA',
      sharedLocalStorage: sharedStorage,
      playbackOwner: true,
    });
    const tabB = await mountTab(hub, {
      label: 'tabB',
      sharedLocalStorage: sharedStorage,
      playbackOwner: false,
    });

    // Sub-case A: Lost lease between click (HTTP 200) and wake.
    playButton(tabA.panel, item.id).click();
    await vi.waitFor(() => {
      expect(hub.pendingWakes).toHaveLength(1);
    });
    // Wait for Sub-case A's HTTP 200 response to be reconciled by the panel.
    await new Promise((r) => setTimeout(r, 10));
    await tabA.panel.updateComplete;

    // Lease transfers to Tab B before Hub executes the queued wake.
    hub.transferLease(tabB.deviceId);
    await tabA.panel.updateComplete;

    expect(playNoticeText(tabA.panel, item.id)).toBe(
      'Voice audio control changed for this tab. Select Listen here, then try again.'
    );
    expect(statusBadgeText(tabA.panel, item.id)).not.toBe('Played');

    // Hub executes stale wake -> refuses lease_not_owner, 0 playback frames sent.
    hub.runPendingManualPlay();
    expect(hub.playbackStarts).toHaveLength(0);

    // Return lease to Tab A.
    hub.transferLease(tabA.deviceId);
    await vi.waitFor(() => {
      expect(tabA.controller.getManualPlayBinding().playbackOwner).toBe(true);
      expect(playButton(tabA.panel, item.id).disabled).toBe(false);
    });

    // Sub-case B: Reconnect / epoch change between click (HTTP 200) and wake.
    playButton(tabA.panel, item.id).click();
    await vi.waitFor(() => {
      expect(hub.pendingWakes).toHaveLength(1);
    });
    await new Promise((r) => setTimeout(r, 10));
    await tabA.panel.updateComplete;

    // Real transport drop + reconnect with incremented session_epoch (epoch 1 -> 2).
    tabA.controller.disconnect();
    await tabA.panel.updateComplete;
    expect(playNoticeText(tabA.panel, item.id)).toBe('Connect Voice to play this update.');
    expect(statusBadgeText(tabA.panel, item.id)).not.toBe('Played');

    // Stale epoch wake is rejected by Hub with 0 frames.
    hub.runPendingManualPlay();
    expect(hub.playbackStarts).toHaveLength(0);

    void tabA.controller.connect();
    await vi.waitFor(() => {
      const b = tabA.controller.getManualPlayBinding();
      expect(b.connected).toBe(true);
      expect(b.sessionEpoch).toBe(2);
      expect(b.playbackOwner).toBe(true);
    });
    await tabA.panel.updateComplete;

    // Fresh click under new epoch + lease succeeds and settles to Played.
    hub.autoRunManualWake = true;
    playButton(tabA.panel, item.id).click();
    await vi.waitFor(() => {
      expect(statusBadgeText(tabA.panel, item.id)).toBe('Played');
    });
    expect(hub.playbackStarts).toHaveLength(1);
  });

  it('4. prefs.Enabled=false between click and wake & during synthesis refuses cleanly without claiming or sending frames', async () => {
    const item = makeUpdate({ id: 'upd-disabled', delivery_status: 'card_only', revision: 1 });
    const hub = new SyntheticVoiceHub({ updates: [item] });
    hub.autoRunManualWake = false;
    vi.stubGlobal('fetch', hub.fetch);

    const tab = await mountTab(hub, {
      label: 'tabA',
      sharedLocalStorage: new MemoryStorage(),
    });

    // Sub-case A: prefs.enabled=false between click and wake.
    playButton(tab.panel, item.id).click();
    await vi.waitFor(() => {
      expect(hub.pendingWakes).toHaveLength(1);
    });
    hub.prefs = { ...hub.prefs, enabled: false, revision: hub.prefs.revision + 1 };
    hub.runPendingManualPlay();

    await vi.waitFor(() => {
      expect(playNoticeText(tab.panel, item.id)).toBe(
        'Proactive updates are turned off for your account.'
      );
    });
    expect(hub.playbackStarts).toHaveLength(0);
    expect(statusBadgeText(tab.panel, item.id)).not.toBe('Played');
    expect(playNoticeText(tab.panel, item.id)).not.toContain('Audio unavailable');

    // Sub-case B: prefs.enabled=false during synthesis (aborts before claim and frames).
    hub.prefs = { ...hub.prefs, enabled: true, revision: hub.prefs.revision + 1 };
    hub.nextSynthMode = { kind: 'disable_during_synth' };
    playButton(tab.panel, item.id).click();
    await vi.waitFor(() => {
      expect(hub.pendingWakes).toHaveLength(1);
    });
    hub.runPendingManualPlay();

    await vi.waitFor(() => {
      expect(playNoticeText(tab.panel, item.id)).toBe(
        'Proactive updates are turned off for your account.'
      );
    });
    expect(hub.playbackStarts).toHaveLength(0);
    expect(hub.updates[0].delivery_status).toBe('card_only');
    expect(statusBadgeText(tab.panel, item.id)).not.toBe('Played');
  });

  it('5. device.muted blocks cleanly without unmuting, while prefs.muted_agent_ids plays once without unmuting', async () => {
    const item = makeUpdate({
      id: 'upd-mute-scope',
      sender_agent_id: 'agent-muted',
      delivery_status: 'card_only',
      revision: 1,
    });
    const hub = new SyntheticVoiceHub({
      updates: [item],
      prefs: { muted_agent_ids: ['agent-muted'] },
    });
    vi.stubGlobal('fetch', hub.fetch);

    const sharedStorage = new MemoryStorage();
    const tab = await mountTab(hub, {
      label: 'tabA',
      sharedLocalStorage: sharedStorage,
    });

    // Hydrate device as muted -> Play blocks locally, 0 POSTs, 0 device unmute PUTs, no "Audio unavailable.".
    const dev = hub.getOrCreateDevice(tab.installationId);
    hub.devices.set(tab.installationId, { ...dev, muted: true, revision: dev.revision + 1 });
    await tab.store.hydrateDevicePermission();
    await tab.panel.updateComplete;

    playButton(tab.panel, item.id).click();
    await tab.panel.updateComplete;

    expect(hub.actionPostRequests).toHaveLength(0);
    expect(hub.devicePutRequests).toHaveLength(0);
    expect(playNoticeText(tab.panel, item.id)).toBe('Muted on this device. Unmute to play.');
    expect(playNoticeText(tab.panel, item.id)).not.toContain('Audio unavailable');

    // Unmute device; sender agent remains in prefs.muted_agent_ids -> plays once without unmuting source.
    hub.devices.set(tab.installationId, { ...dev, muted: false, revision: dev.revision + 2 });
    await tab.store.hydrateDevicePermission();
    await tab.panel.updateComplete;

    playButton(tab.panel, item.id).click();
    await vi.waitFor(() => {
      expect(statusBadgeText(tab.panel, item.id)).toBe('Played');
    });
    expect(hub.playbackStarts).toHaveLength(1);
    expect(hub.prefs.muted_agent_ids).toEqual(['agent-muted']);
    expect(hub.prefsPutRequests).toHaveLength(0);
    expect(hub.devicePutRequests).toHaveLength(0);
  });

  it('6. eligible speech failure emits display-only "Audio unavailable." once across SSE + WS (both orders) with no status mutation to spoken', async () => {
    const itemSseFirst = makeUpdate({
      id: 'upd-synth-fail-sse',
      delivery_status: 'card_only',
      cursor_seq: 10,
      revision: 1,
    });
    const itemWsFirst = makeUpdate({
      id: 'upd-synth-fail-ws',
      delivery_status: 'card_only',
      cursor_seq: 11,
      revision: 1,
    });
    const hub = new SyntheticVoiceHub({ updates: [itemSseFirst, itemWsFirst] });
    vi.stubGlobal('fetch', hub.fetch);

    const tab = await mountTab(hub, {
      label: 'tabA',
      sharedLocalStorage: new MemoryStorage(),
    });

    // Order A: SSE play_refused(synth_failed) arrives before WS display-only caption.update.
    hub.nextSynthMode = { kind: 'synth_failed', order: 'sse_first' };
    playButton(tab.panel, itemSseFirst.id).click();

    await vi.waitFor(() => {
      expect(playNoticeText(tab.panel, itemSseFirst.id)).toBe('Audio unavailable.');
    });
    expect(
      tab.panel.renderRoot.querySelectorAll(`[data-play-notice="${itemSseFirst.id}"]`)
    ).toHaveLength(1);
    expect(tab.panel.renderRoot.querySelectorAll('[role="status"]')).toHaveLength(1);
    expect(hub.updates[0].delivery_status).toBe('card_only');
    expect(statusBadgeText(tab.panel, itemSseFirst.id)).not.toBe('Played');
    expect(playButton(tab.panel, itemSseFirst.id).disabled).toBe(false);

    // Order B: WS display-only caption.update arrives before SSE play_refused(verify_rejected).
    hub.nextSynthMode = { kind: 'verify_rejected', order: 'ws_first' };
    playButton(tab.panel, itemWsFirst.id).click();

    await vi.waitFor(() => {
      expect(playNoticeText(tab.panel, itemWsFirst.id)).toBe('Audio unavailable.');
    });
    expect(
      tab.panel.renderRoot.querySelectorAll(`[data-play-notice="${itemWsFirst.id}"]`)
    ).toHaveLength(1);
    expect(hub.updates[1].delivery_status).toBe('card_only');
    expect(statusBadgeText(tab.panel, itemWsFirst.id)).not.toBe('Played');
    expect(playButton(tab.panel, itemWsFirst.id).disabled).toBe(false);
  });

  it('7. A-wins / B-409 conflict on same-revision retry: B discards buffered state and never falsely claims Played', async () => {
    const item = makeUpdate({ id: 'upd-race-409', delivery_status: 'card_only', revision: 1 });
    const hub = new SyntheticVoiceHub({ updates: [item] });
    vi.stubGlobal('fetch', hub.fetch);

    const tab = await mountTab(hub, {
      label: 'tabA',
      sharedLocalStorage: new MemoryStorage(),
      timeoutMs: 120,
    });

    // Hold both Attempt A and Attempt B HTTP POSTs at rev 1.
    hub.holdNextActionPosts(2);

    // Attempt A clicks Play -> held -> times out after 35ms.
    playButton(tab.panel, item.id).click();
    await vi.waitFor(() => {
      expect(hub.heldActionPostCount).toBe(1);
    });
    await vi.waitFor(() => {
      expect(playNoticeText(tab.panel, item.id)).toBe(
        'Could not start audio in this tab. Try again.'
      );
    });
    expect(playButton(tab.panel, item.id).disabled).toBe(false);

    // Attempt B retries at same rev 1 -> held (tracker marks requiresHttpCommitBeforeRefusal=true).
    playButton(tab.panel, item.id).click();
    await vi.waitFor(() => {
      expect(hub.heldActionPostCount).toBe(2);
    });

    // Release Attempt A -> A wins rev 2, claims rev 3, plays via WS, acks completed -> spoken rev 4
    // while B's HTTP POST is still in flight!
    hub.releaseHeldActionPost(0);
    await vi.waitFor(() => {
      expect(hub.updates[0].delivery_status).toBe('spoken');
      expect(hub.updates[0].revision).toBe(4);
    });

    // Now release Attempt B -> Hub returns 409 revision_conflict -> B discards buffered state
    // and triggers conflict refetch (showing authoritative conflict banner rather than claiming B won).
    hub.releaseHeldActionPost(0);
    await vi.waitFor(() => {
      const conflictBanner = tab.panel.renderRoot.querySelector('[data-updates-conflict-notice]');
      expect(conflictBanner?.textContent).toContain('Update state changed: Played.');
    });
    expect(hub.playbackStarts).toHaveLength(1);
    expect(playButton(tab.panel, item.id).disabled).toBe(false);
  });

  it('8. buffered earlyRefusal and earlySettlement are delivered exactly once on HTTP acceptance', async () => {
    const itemRefusal = makeUpdate({
      id: 'upd-early-refusal',
      delivery_status: 'card_only',
      cursor_seq: 10,
      revision: 1,
    });
    const itemSettle = makeUpdate({
      id: 'upd-early-settle',
      delivery_status: 'card_only',
      cursor_seq: 11,
      revision: 1,
    });
    const hub = new SyntheticVoiceHub({ updates: [itemRefusal, itemSettle] });
    hub.autoRunManualWake = false;
    vi.stubGlobal('fetch', hub.fetch);

    const tab = await mountTab(hub, {
      label: 'tabA',
      sharedLocalStorage: new MemoryStorage(),
      timeoutMs: 120,
    });
    const binding = tab.controller.getManualPlayBinding();

    // --- Part A: Buffered earlyRefusal flushed once on HTTP 200 ---
    hub.holdNextActionPosts(2);
    playButton(tab.panel, itemRefusal.id).click();
    await vi.waitFor(() => expect(hub.heldActionPostCount).toBe(1));
    await vi.waitFor(() => {
      expect(playNoticeText(tab.panel, itemRefusal.id)).toBe(
        'Could not start audio in this tab. Try again.'
      );
    });

    // Retry B at same rev 1 (held -> ambiguous pre-HTTP window).
    playButton(tab.panel, itemRefusal.id).click();
    await vi.waitFor(() => expect(hub.heldActionPostCount).toBe(2));

    // Drop Attempt A's stale request (simulate network drop) and emit an early play_refused
    // for rev 2 BEFORE B's HTTP 200 resolves -> buffered by VoiceManualPlayTracker.
    hub.emitSseWake({
      kind: 'update_changed',
      action: 'play_refused',
      update_id: itemRefusal.id,
      revision: 2,
      reason: 'foreground_busy',
      installation_id: binding.installationId,
      device_id: binding.deviceId,
      session_id: binding.sessionId!,
      session_epoch: binding.sessionEpoch,
      lease_generation: binding.leaseGeneration,
    });
    await tab.panel.updateComplete;
    // Still buffered — not displayed yet!
    expect(playNoticeText(tab.panel, itemRefusal.id)).toBeNull();

    // Release B's HTTP 200 (index 1) -> recordHttpAccepted flushes earlyRefusal once!
    hub.releaseHeldActionPost(1);
    await vi.waitFor(() => {
      expect(playNoticeText(tab.panel, itemRefusal.id)).toBe(BUSY_NEUTRAL_FEEDBACK);
    });
    expect(playNoticeText(tab.panel, itemRefusal.id)).not.toContain('Finish the active voice turn');
    // Single live region (no role="alert" double-announcement) with identical visible text.
    const noticeElEarly = tab.panel.renderRoot.querySelector(
      `[data-play-notice="${itemRefusal.id}"]`
    );
    expect(noticeElEarly?.getAttribute('role')).toBeNull();
    const liveRegionEarly = tab.panel.renderRoot
      .querySelector('[data-updates-live-region]')
      ?.textContent?.trim();
    expect(liveRegionEarly).toBe(BUSY_NEUTRAL_FEEDBACK);
    expect(liveRegionEarly).not.toContain('Finish the active voice turn');
    expect(playButton(tab.panel, itemRefusal.id).disabled).toBe(false);
    // Clean up held attempt A (will 409 and be ignored by attemptId fence).
    hub.releaseHeldActionPost(0);

    // --- Part B: Buffered earlySettlement flushed once on HTTP 200 ---
    hub.holdNextActionPosts(2);
    playButton(tab.panel, itemSettle.id).click();
    await vi.waitFor(() => expect(hub.heldActionPostCount).toBe(1));
    await vi.waitFor(() => {
      expect(playNoticeText(tab.panel, itemSettle.id)).toBe(
        'Could not start audio in this tab. Try again.'
      );
    });

    // Retry B at same rev 1 (held).
    playButton(tab.panel, itemSettle.id).click();
    await vi.waitFor(() => expect(hub.heldActionPostCount).toBe(2));

    // Before B's HTTP 200 returns, simulate early claiming (rev 3) + spoken (rev 4) delta
    // arriving over SSE while B is still waiting for its HTTP 200 (buffered).
    const idx = hub.updates.findIndex((u) => u.id === itemSettle.id);
    hub.updates[idx] = {
      ...hub.updates[idx],
      delivery_status: 'claiming',
      revision: 3,
      cursor_seq: ++hub.cursorSeq,
    };
    hub.emitSseWake({ kind: 'update_changed', cursor_seq: hub.cursorSeq });
    await vi.waitFor(() => {
      expect(statusBadgeText(tab.panel, itemSettle.id)).toBe('Playing');
    });

    hub.updates[idx] = {
      ...hub.updates[idx],
      delivery_status: 'spoken',
      revision: 4,
      cursor_seq: ++hub.cursorSeq,
    };
    hub.emitSseWake({ kind: 'update_changed', cursor_seq: hub.cursorSeq });
    await vi.waitFor(() => {
      expect(statusBadgeText(tab.panel, itemSettle.id)).toBe('Played');
    });

    // Restore server revision to 1 so B's HTTP 200 returns committed revision 2 cleanly,
    // exercising recordHttpAccepted's buffered earlySettlement flush.
    hub.updates[idx] = {
      ...hub.updates[idx],
      delivery_status: 'card_only',
      revision: 1,
    };
    hub.releaseHeldActionPost(1);
    await vi.waitFor(() => {
      expect(playButton(tab.panel, itemSettle.id).disabled).toBe(false);
    });
    // Buffered earlySettlement cleared the prior timeout notice and unlocked the card!
    expect(playNoticeText(tab.panel, itemSettle.id)).toBeNull();
    // Clean up held attempt A and flush its 409 conflict refetch before teardown.
    hub.releaseHeldActionPost(0);
    await new Promise((r) => setTimeout(r, 10));
  });

  it('9. B-wins / stale A-409 on same-revision retry: B Played stands without conflict alert or refetch', async () => {
    const item = makeUpdate({
      id: 'upd-race-b-wins-a-409',
      delivery_status: 'card_only',
      revision: 1,
    });
    const hub = new SyntheticVoiceHub({ updates: [item] });
    vi.stubGlobal('fetch', hub.fetch);

    const tab = await mountTab(hub, {
      label: 'tabA',
      sharedLocalStorage: new MemoryStorage(),
      timeoutMs: 120,
    });

    // Hold both Attempt A and Attempt B HTTP POSTs at rev 1.
    hub.holdNextActionPosts(2);

    // Attempt A clicks Play -> held -> times out locally.
    playButton(tab.panel, item.id).click();
    await vi.waitFor(() => {
      expect(hub.heldActionPostCount).toBe(1);
    });
    await vi.waitFor(() => {
      expect(playNoticeText(tab.panel, item.id)).toBe(
        'Could not start audio in this tab. Try again.'
      );
    });
    expect(playButton(tab.panel, item.id).disabled).toBe(false);

    // Attempt B retries at same rev 1 -> held.
    playButton(tab.panel, item.id).click();
    await vi.waitFor(() => {
      expect(hub.heldActionPostCount).toBe(2);
    });

    // Release Attempt B FIRST -> B wins rev 2, claims rev 3, plays via WS, acks completed -> spoken rev 4.
    hub.releaseHeldActionPost(1);
    await vi.waitFor(() => {
      expect(hub.updates[0].delivery_status).toBe('spoken');
      expect(hub.updates[0].revision).toBe(4);
    });
    await vi.waitFor(() => {
      expect(statusBadgeText(tab.panel, item.id)).toBe('Played');
      expect(playButton(tab.panel, item.id).disabled).toBe(false);
    });
    expect(playNoticeText(tab.panel, item.id)).toBeNull();

    const listFetchesBeforeLateA = hub.updateListFetchCount;

    // Now release stale Attempt A -> Hub returns 409 revision_conflict.
    // Rejected recordHttpFailed must NOT refetch, set a conflict banner, or show a play error.
    hub.releaseHeldActionPost(0);
    await new Promise((resolve) => setTimeout(resolve, 50));
    await tab.panel.updateComplete;

    expect(tab.panel.renderRoot.querySelector('[data-updates-conflict-notice]')).toBeNull();
    expect(playNoticeText(tab.panel, item.id)).toBeNull();
    expect(statusBadgeText(tab.panel, item.id)).toBe('Played');
    expect(hub.updateListFetchCount).toBe(listFetchesBeforeLateA);
    expect(hub.playbackStarts).toHaveLength(1);
    expect(playButton(tab.panel, item.id).disabled).toBe(false);
  });

  it('10. refused claim (not_audio_ready) never marks Played and unlocks for retry after Listen here', async () => {
    const item = makeUpdate({
      id: 'upd-refused-not-audio-ready',
      delivery_status: 'card_only',
      revision: 1,
    });
    const hub = new SyntheticVoiceHub({ updates: [item] });
    hub.autoRunManualWake = false;
    vi.stubGlobal('fetch', hub.fetch);

    const tab = await mountTab(hub, {
      label: 'tabA',
      sharedLocalStorage: new MemoryStorage(),
    });

    playButton(tab.panel, item.id).click();
    await vi.waitFor(() => {
      expect(hub.pendingWakes).toHaveLength(1);
    });

    // Simulate Hub refusing the claim with play_refused(not_audio_ready).
    const wake = hub.pendingWakes.shift()!;
    hub.emitSseWake({
      kind: 'update_changed',
      action: 'play_refused',
      update_id: wake.updateId,
      revision: wake.committedRevision,
      reason: 'not_audio_ready',
      installation_id: wake.request.installation_id,
      device_id: wake.request.device_id,
      session_id: wake.request.session_id,
      session_epoch: wake.request.session_epoch,
      lease_generation: wake.request.lease_generation,
      cursor_seq: 1,
    });

    await vi.waitFor(() => {
      expect(playNoticeText(tab.panel, item.id)).toBe(
        'Keep this tab open and audio ready, then try again.'
      );
    });
    expect(playNoticeText(tab.panel, item.id)).not.toContain('Audio unavailable');
    expect(statusBadgeText(tab.panel, item.id)).not.toBe('Played');
    expect(hub.updates[0].delivery_status).toBe('card_only');
    expect(hub.playbackStarts).toHaveLength(0);
    expect(playButton(tab.panel, item.id).disabled).toBe(false);

    // After Listen here (claimPlayback), a fresh manual Play succeeds and settles to Played.
    tab.controller.claimPlayback();
    hub.autoRunManualWake = true;
    playButton(tab.panel, item.id).click();
    await vi.waitFor(() => {
      expect(statusBadgeText(tab.panel, item.id)).toBe('Played');
    });
    expect(hub.playbackStarts).toHaveLength(1);
    expect(playNoticeText(tab.panel, item.id)).toBeNull();
  });

  it('11. manual Play HTTP reconciliation does not advance feed cursor past an unseen delayed-SSE update', async () => {
    const a = makeUpdate({
      id: 'upd-a',
      delivery_status: 'card_only',
      cursor_seq: 10,
      revision: 1,
    });
    const hub = new SyntheticVoiceHub({ updates: [a] });
    hub.autoRunManualWake = false;
    vi.stubGlobal('fetch', hub.fetch);

    const tab = await mountTab(hub, {
      label: 'tabA',
      sharedLocalStorage: new MemoryStorage(),
    });

    // Insert update B at cursor 21 without delivering its SSE wake yet.
    const b = makeUpdate({
      id: 'upd-b',
      delivery_status: 'card_only',
      cursor_seq: ++hub.cursorSeq,
      revision: 1,
    });
    hub.updates.push(b);

    // Click Play on A -> HTTP 200 reconciles A at rev 2, cursor 22.
    playButton(tab.panel, a.id).click();
    await vi.waitFor(() => {
      expect(hub.updates[0].revision).toBe(2);
      expect(hub.pendingWakes).toHaveLength(1);
    });
    // Wait for the HTTP 200 response microtask to reconcile in the panel before emitting B's wake.
    await new Promise((resolve) => setTimeout(resolve, 20));
    await tab.panel.updateComplete;

    // Now release the delayed SSE wake for B (cursor 21) and complete A's manual Play.
    hub.emitSseWake({ kind: 'update_changed', cursor_seq: b.cursor_seq });
    hub.runPendingManualPlay();

    // Delta fetch must still see B (not skipped by A's single-row cursor 22) and A settles to Played.
    await vi.waitFor(() => {
      expect(tab.panel.renderRoot.querySelector(`[data-update-card="${b.id}"]`)).not.toBeNull();
      expect(statusBadgeText(tab.panel, a.id)).toBe('Played');
    });
  });

  it('12. two successive card_only Play attempts after silent turns with mic off show neutral busy feedback, recover without auto-play, and clear stale warnings', async () => {
    const card1 = makeUpdate({
      id: 'upd-silent-1',
      delivery_status: 'card_only',
      cursor_seq: 10,
      revision: 1,
    });
    const card2 = makeUpdate({
      id: 'upd-silent-2',
      delivery_status: 'card_only',
      cursor_seq: 11,
      revision: 1,
    });
    const hub = new SyntheticVoiceHub({ updates: [card1, card2] });
    hub.autoRunManualWake = false;
    vi.stubGlobal('fetch', hub.fetch);

    const tab = await mountTab(hub, {
      label: 'tabA',
      sharedLocalStorage: new MemoryStorage(),
    });
    const tabSession = [...hub.tabs.values()][0];
    expect(tab.controller.getState().micState).toBe('mic_off');

    // Simulate a silent Inbox/Help turn receipt while mic stays off (no audio playback).
    tabSession.socket?.receiveJson({
      v: 1,
      type: 'tool.result',
      epoch: tabSession.epoch,
      turn_id: 1,
      tool: 'check_inbox',
      ok: true,
      summary: 'No unread replies.',
    });
    await tab.panel.updateComplete;
    expect(tab.controller.getState().micState).toBe('mic_off');
    expect(tab.controller.getState().playbackActive).toBe(false);

    // Click Play on card 1 -> Hub refuses with foreground_busy (no local playback, no active draft).
    playButton(tab.panel, card1.id).click();
    await vi.waitFor(() => expect(hub.pendingWakes).toHaveLength(1));
    const wake1 = hub.pendingWakes.shift()!;
    hub.emitSseWake({
      kind: 'update_changed',
      action: 'play_refused',
      update_id: wake1.updateId,
      revision: wake1.committedRevision,
      reason: 'foreground_busy',
      installation_id: wake1.request.installation_id,
      device_id: wake1.request.device_id,
      session_id: wake1.request.session_id,
      session_epoch: wake1.request.session_epoch,
      lease_generation: wake1.request.lease_generation,
      cursor_seq: hub.cursorSeq,
    });

    await vi.waitFor(() => {
      expect(playNoticeText(tab.panel, card1.id)).toBe(BUSY_NEUTRAL_FEEDBACK);
    });
    expect(playNoticeText(tab.panel, card1.id)).not.toContain('Finish the active voice turn');
    // Single live region (no role="alert" double-announcement) with identical visible text.
    expect(
      tab.panel.renderRoot.querySelector(`[data-play-notice="${card1.id}"]`)?.getAttribute('role')
    ).toBeNull();
    const liveEl1 = tab.panel.renderRoot.querySelector('[data-updates-live-region]')!;
    const liveSpan1 = liveEl1.querySelector('span');
    const liveSeq1 = Number(liveEl1.getAttribute('data-announcement-seq'));
    expect(liveEl1.textContent?.trim()).toBe(BUSY_NEUTRAL_FEEDBACK);
    expect(liveEl1.textContent?.trim()).not.toContain('Finish the active voice turn');
    expect(
      tab.panel.renderRoot.querySelector(`[data-busy-stop-playback="${card1.id}"]`)
    ).toBeNull();
    const backBtn1 = tab.panel.renderRoot.querySelector<HTMLButtonElement>(
      `[data-busy-back-to-play="${card1.id}"]`
    );
    expect(backBtn1).not.toBeNull();

    // Click Play on card 2 -> Hub refuses with skipped_busy (same neutral text repeated).
    playButton(tab.panel, card2.id).click();
    await vi.waitFor(() => expect(hub.pendingWakes).toHaveLength(1));
    const wake2 = hub.pendingWakes.shift()!;
    hub.emitSseWake({
      kind: 'update_changed',
      action: 'play_refused',
      update_id: wake2.updateId,
      revision: wake2.committedRevision,
      reason: 'skipped_busy',
      installation_id: wake2.request.installation_id,
      device_id: wake2.request.device_id,
      session_id: wake2.request.session_id,
      session_epoch: wake2.request.session_epoch,
      lease_generation: wake2.request.lease_generation,
      cursor_seq: hub.cursorSeq,
    });

    await vi.waitFor(() => {
      expect(playNoticeText(tab.panel, card2.id)).toBe(BUSY_NEUTRAL_FEEDBACK);
    });
    expect(playNoticeText(tab.panel, card2.id)).not.toContain('Finish the active voice turn');
    // Repeated identical refusal replaces the keyed live-region child and increments seq so AT announces cleanly.
    const liveSeq2 = Number(liveEl1.getAttribute('data-announcement-seq'));
    const liveSpan2 = liveEl1.querySelector('span');
    expect(liveEl1.textContent?.trim()).toBe(BUSY_NEUTRAL_FEEDBACK);
    expect(liveSeq2).toBeGreaterThan(liveSeq1);
    expect(liveSpan2).not.toBeNull();
    expect(liveSpan2).not.toBe(liveSpan1);
    expect(
      tab.panel.renderRoot.querySelector(`[data-busy-stop-playback="${card2.id}"]`)
    ).toBeNull();

    // Return to Play on card 1 clears its notice and focuses Play without auto-playing (zero extra POSTs).
    const postsBeforeReturn = hub.actionPostRequests.length;
    backBtn1!.click();
    await tab.panel.updateComplete;
    expect(playNoticeText(tab.panel, card1.id)).toBeNull();
    expect(tab.panel.shadowRoot?.activeElement).toBe(playButton(tab.panel, card1.id));
    expect(hub.actionPostRequests.length).toBe(postsBeforeReturn);
    expect(hub.playbackStarts).toHaveLength(0);

    // Return to Play on card 2 clears the last obsolete busy notice AND clears the live region.
    const backBtn2 = tab.panel.renderRoot.querySelector<HTMLButtonElement>(
      `[data-busy-back-to-play="${card2.id}"]`
    );
    expect(backBtn2).not.toBeNull();
    backBtn2!.click();
    await tab.panel.updateComplete;
    expect(playNoticeText(tab.panel, card2.id)).toBeNull();
    expect(liveEl1.textContent?.trim()).toBe('');

    // Explicit separate Play taps on card 1 then card 2 both succeed and leave no stale notices.
    hub.autoRunManualWake = true;
    playButton(tab.panel, card1.id).click();
    await vi.waitFor(() => {
      expect(statusBadgeText(tab.panel, card1.id)).toBe('Played');
    });
    expect(playNoticeText(tab.panel, card1.id)).toBeNull();

    playButton(tab.panel, card2.id).click();
    await vi.waitFor(() => {
      expect(statusBadgeText(tab.panel, card2.id)).toBe('Played');
    });
    expect(playNoticeText(tab.panel, card2.id)).toBeNull();
    expect(hub.playbackStarts).toHaveLength(2);
  });

  it('13. confirmed local playback shows Stop playback (stops only local playback, zero auto-play, focuses Play, clears stale warning, explicit Play succeeds)', async () => {
    const item = makeUpdate({
      id: 'upd-local-playback-busy',
      delivery_status: 'card_only',
      revision: 1,
    });
    const hub = new SyntheticVoiceHub({ updates: [item] });
    hub.autoRunManualWake = false;
    vi.stubGlobal('fetch', hub.fetch);

    const tab = await mountTab(hub, {
      label: 'tabA',
      sharedLocalStorage: new MemoryStorage(),
    });
    tab.audio.autoRender = false;
    const tabSession = [...hub.tabs.values()][0];

    // Start a confirmed local non-proactive playback stream on this tab's VoiceController.
    const localGen = hub.playbackGenSeq++;
    const localPlaybackId = 'pb_local_reply_1';
    tabSession.socket?.receiveJson({
      v: 1,
      type: 'playback.start',
      epoch: tabSession.epoch,
      playback_id: localPlaybackId,
      stream_id: 1,
      generation: localGen,
      message_ids: ['msg-local-1'],
      kind: 'reply',
      audio: defaultAudioFormat(),
      total_frames: 2,
      start_seq: 0,
    });
    tabSession.socket?.receiveBinary(
      encodeAudioFrame({
        version: VOICE_PROTOCOL_VERSION,
        kind: FrameKind.Playback,
        flags: FrameFlags.None,
        streamId: 1,
        epoch: tabSession.epoch,
        generation: localGen,
        sequence: 0,
        payload: makeNonzeroPcm(),
      })
    );
    await vi.waitFor(() => {
      expect(tab.controller.getState().playbackActive).toBe(true);
      expect(tab.controller.getState().activePlaybackId).toBe(localPlaybackId);
    });

    // Click Play -> Hub refuses with foreground_busy while local playback is confirmed active.
    playButton(tab.panel, item.id).click();
    await vi.waitFor(() => expect(hub.pendingWakes).toHaveLength(1));
    const wake = hub.pendingWakes.shift()!;
    hub.emitSseWake({
      kind: 'update_changed',
      action: 'play_refused',
      update_id: wake.updateId,
      revision: wake.committedRevision,
      reason: 'foreground_busy',
      installation_id: wake.request.installation_id,
      device_id: wake.request.device_id,
      session_id: wake.request.session_id,
      session_epoch: wake.request.session_epoch,
      lease_generation: wake.request.lease_generation,
      cursor_seq: hub.cursorSeq,
    });

    await vi.waitFor(() => {
      expect(playNoticeText(tab.panel, item.id)).toBe(BUSY_LOCAL_PLAYBACK_FEEDBACK);
    });
    expect(
      tab.panel.renderRoot.querySelector(`[data-play-notice="${item.id}"]`)?.getAttribute('role')
    ).toBeNull();
    expect(
      tab.panel.renderRoot.querySelector('[data-updates-live-region]')?.textContent?.trim()
    ).toBe(BUSY_LOCAL_PLAYBACK_FEEDBACK);
    const stopBtn = tab.panel.renderRoot.querySelector<HTMLButtonElement>(
      `[data-busy-stop-playback="${item.id}"]`
    );
    expect(stopBtn).not.toBeNull();

    // Negative control: refusal alone must NOT stop the active local playback.
    expect(tab.controller.getState().playbackActive).toBe(true);

    // Click Stop playback: interrupts ONLY that local playback, clears stale warning, focuses Play, ZERO auto-play.
    const postsBeforeStop = hub.actionPostRequests.length;
    stopBtn!.click();
    await vi.waitFor(() => {
      expect(tab.controller.getState().playbackActive).toBe(false);
    });
    await tab.panel.updateComplete;
    expect(playNoticeText(tab.panel, item.id)).toBeNull();
    expect(tab.panel.shadowRoot?.activeElement).toBe(playButton(tab.panel, item.id));
    expect(hub.actionPostRequests.length).toBe(postsBeforeStop);
    expect(hub.playbackStarts).toHaveLength(0);

    // Verify WS cancel was scoped specifically to localPlaybackId (not a global un-scoped cancel).
    const cancels = (tabSession.socket?.sentJson ?? []).filter(
      (msg) => msg.type === 'session.cancel'
    );
    expect(cancels).toHaveLength(1);
    expect(cancels[0].playback_id).toBe(localPlaybackId);
    expect(
      hub.receivedAcks.some((a) => a.playback_id === localPlaybackId && a.status === 'interrupted')
    ).toBe(true);

    // Separate explicit Play tap after recovery plays cleanly to Played.
    tab.audio.autoRender = true;
    hub.autoRunManualWake = true;
    playButton(tab.panel, item.id).click();
    await vi.waitFor(() => {
      expect(statusBadgeText(tab.panel, item.id)).toBe('Played');
    });
    expect(hub.playbackStarts).toHaveLength(1);
    expect(playNoticeText(tab.panel, item.id)).toBeNull();
  });

  it('14. unknown/remote busy (no confirmed local playback) uses neutral busy fallback and clears stale local-playback notice when playback ends naturally', async () => {
    const item = makeUpdate({
      id: 'upd-unknown-remote-busy',
      delivery_status: 'card_only',
      revision: 1,
    });
    const hub = new SyntheticVoiceHub({ updates: [item] });
    hub.autoRunManualWake = false;
    vi.stubGlobal('fetch', hub.fetch);

    const tab = await mountTab(hub, {
      label: 'tabA',
      sharedLocalStorage: new MemoryStorage(),
    });
    const tabSession = [...hub.tabs.values()][0];

    // Part A: foreground_busy with no confirmed local playback falls back to neutral copy + Return to Play.
    playButton(tab.panel, item.id).click();
    await vi.waitFor(() => expect(hub.pendingWakes).toHaveLength(1));
    const wake1 = hub.pendingWakes.shift()!;
    hub.emitSseWake({
      kind: 'update_changed',
      action: 'play_refused',
      update_id: wake1.updateId,
      revision: wake1.committedRevision,
      reason: 'foreground_busy',
      installation_id: wake1.request.installation_id,
      device_id: wake1.request.device_id,
      session_id: wake1.request.session_id,
      session_epoch: wake1.request.session_epoch,
      lease_generation: wake1.request.lease_generation,
      cursor_seq: hub.cursorSeq,
    });

    await vi.waitFor(() => {
      expect(playNoticeText(tab.panel, item.id)).toBe(BUSY_NEUTRAL_FEEDBACK);
    });
    expect(playNoticeText(tab.panel, item.id)).not.toContain('Finish the active voice turn');
    expect(tab.panel.renderRoot.querySelector(`[data-busy-stop-playback="${item.id}"]`)).toBeNull();
    expect(
      tab.panel.renderRoot.querySelector(`[data-busy-back-to-play="${item.id}"]`)
    ).not.toBeNull();

    // Part B: If local playback starts, refuses with Stop playback, then finishes naturally,
    // both the stale card notice and obsolete live-region text clear automatically without auto-play.
    tab.audio.autoRender = false;
    const gen = hub.playbackGenSeq++;
    const pbId = 'pb_local_natural_end';
    tabSession.socket?.receiveJson({
      v: 1,
      type: 'playback.start',
      epoch: tabSession.epoch,
      playback_id: pbId,
      stream_id: 1,
      generation: gen,
      message_ids: ['msg-nat-1'],
      kind: 'reply',
      audio: defaultAudioFormat(),
      total_frames: 1,
      start_seq: 0,
    });
    tabSession.socket?.receiveBinary(
      encodeAudioFrame({
        version: VOICE_PROTOCOL_VERSION,
        kind: FrameKind.Playback,
        flags: FrameFlags.None,
        streamId: 1,
        epoch: tabSession.epoch,
        generation: gen,
        sequence: 0,
        payload: makeNonzeroPcm(),
      })
    );
    tabSession.socket?.receiveJson({
      v: 1,
      type: 'playback.end',
      epoch: tabSession.epoch,
      playback_id: pbId,
      generation: gen,
      reason: 'generated',
      last_sent_seq: 0,
    });
    await vi.waitFor(() => {
      expect(tab.controller.getState().playbackActive).toBe(true);
    });

    playButton(tab.panel, item.id).click();
    await vi.waitFor(() => expect(hub.pendingWakes).toHaveLength(1));
    const wake2 = hub.pendingWakes.shift()!;
    hub.emitSseWake({
      kind: 'update_changed',
      action: 'play_refused',
      update_id: wake2.updateId,
      revision: wake2.committedRevision,
      reason: 'foreground_busy',
      installation_id: wake2.request.installation_id,
      device_id: wake2.request.device_id,
      session_id: wake2.request.session_id,
      session_epoch: wake2.request.session_epoch,
      lease_generation: wake2.request.lease_generation,
      cursor_seq: hub.cursorSeq,
    });
    await vi.waitFor(() => {
      expect(playNoticeText(tab.panel, item.id)).toBe(BUSY_LOCAL_PLAYBACK_FEEDBACK);
    });

    // Natural playback completion clears both the stale card warning and obsolete live-region text.
    const postsBeforeFinish = hub.actionPostRequests.length;
    tab.audio.flushPendingRenders();
    await vi.waitFor(() => {
      expect(tab.controller.getState().playbackActive).toBe(false);
    });
    await tab.panel.updateComplete;
    expect(playNoticeText(tab.panel, item.id)).toBeNull();
    expect(
      tab.panel.renderRoot.querySelector('[data-updates-live-region]')?.textContent?.trim()
    ).toBe('');
    expect(hub.actionPostRequests.length).toBe(postsBeforeFinish);
  });
});
