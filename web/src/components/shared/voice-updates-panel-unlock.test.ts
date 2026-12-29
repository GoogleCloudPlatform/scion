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
 * Suspended audio output recovery on Updates panel explicit manual Play
 * (ptone/scion#13204).
 *
 * Covers the M1-M6 control matrix and hardening invariants against real
 * `VoiceController.prepareManualPlayOutput()` and `ScionVoiceUpdatesPanel`:
 *  - M1: suspended AudioContext -> resumes + activity.update(audio_ready: true)
 *        before app.readiness(true, true, 'mic_off') + 1 Play POST -> spoken
 *  - M2: rejected / still-suspended / timed-out never-resolving unlock ->
 *        0 Play, 0 false readiness, lock released, late completion ignored,
 *        honest copy + enabled Play button, 0 auto-retry
 *  - M3: hidden tab (pre + mid-resume)
 *  - M4: expired authorization (4401 pre + mid-resume)
 *  - M5: changed lease during resume (lost + generation bump; no "Listen here" if still owner)
 *  - M6: healthy control + same-card double-click guard + concurrent cross-card tap guard
 *  - Auto-announcements OFF owner works cleanly
 *  - Respects actual mic state without activating microphone
 *  - Delayed WS readiness vs earlier HTTP: honest refusal, then fresh explicit retry succeeds
 *  - Dismiss / replacement / teardown mid-resume: 0 stale Play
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
  AUDIO_UNAVAILABLE_COPY,
  AUDIO_UNLOCK_FAILED_COPY,
  LEASE_CHANGED_STILL_OWNER_COPY,
} from '../../client/voice-manual-play.js';
import { RECONNECT_PREFLIGHT_COPY } from '../../client/voice-reconnect-preflight.js';
import { stateManager } from '../../client/state.js';
import {
  resetVoiceProactiveStoreForTests,
  VoiceProactiveStore,
  type PostUpdateActionRequest,
  type VoiceDevicePermission,
  type VoiceProactivePreferences,
  type VoiceProactiveUpdate,
  type VoiceProactiveWakeDetail,
} from '../../client/voice-proactive.js';
import './voice-updates-panel.js';
import type {
  ScionVoiceUpdatesPanel,
  VoiceManualPlayControllerSeam,
} from './voice-updates-panel.js';

const NOW = '2026-12-29T04:15:00Z';
const READINESS_TTL_MS = 20_000;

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

interface Deferred<T> {
  promise: Promise<T>;
  resolve: (value: T) => void;
  reject: (err: unknown) => void;
}

function createDeferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

class ControllableUnlockAudioEngine implements VoiceAudioEngine {
  outputRunning = true;
  unlockCalls = 0;
  resumeCalls = 0;
  micAcquireCalls = 0;
  autoRender = true;
  resumeImpl: () => Promise<boolean> = () => {
    this.outputRunning = true;
    return Promise.resolve(true);
  };
  private interruptionListener: (() => void) | null = null;

  isOutputRunning(): boolean {
    return this.outputRunning;
  }

  unlockPlayback(): void {
    this.unlockCalls++;
  }

  resumePlaybackOutput(): Promise<boolean> {
    this.resumeCalls++;
    if (this.outputRunning) return Promise.resolve(true);
    return this.resumeImpl().catch(() => false);
  }

  setOutputInterruptionListener(listener: (() => void) | null): void {
    this.interruptionListener = listener;
  }

  triggerOutputInterruption(): void {
    this.outputRunning = false;
    this.interruptionListener?.();
  }

  acquireMicrophone(): Promise<MediaStream> {
    this.micAcquireCalls++;
    return Promise.reject(new Error('microphone must never be activated on Updates Play'));
  }

  stopMediaStream(_stream: MediaStream | null | undefined): void {}

  startCaptureWorklet(
    _stream: MediaStream,
    _format: AudioFormat,
    _onPcmFrame: (pcm: Uint8Array) => void
  ): Promise<VoiceAudioCaptureSession> {
    this.micAcquireCalls++;
    return Promise.reject(new Error('capture must never be activated on Updates Play'));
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
    if (this.autoRender) {
      queueMicrotask(() => {
        onRendered(generation, seq, 0, {
          consumed: true,
          nonzero: true,
          isCue: Boolean(options?.isCue),
        });
      });
    }
    return Promise.resolve();
  }

  flushPlayback(_minGeneration: number): void {}
  dispose(): void {}
}

class SyntheticWebSocket {
  static readonly OPEN = 1;
  static readonly CLOSED = 3;
  binaryType: BinaryType = 'arraybuffer';
  readyState = SyntheticWebSocket.OPEN;
  protocol = 'scion.voice.v1.ext';
  sentJson: Array<Record<string, unknown>> = [];
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;
  private readonly onClientJson: (msg: Record<string, unknown>) => void;

  constructor(onClientJson: (msg: Record<string, unknown>) => void) {
    this.onClientJson = onClientJson;
  }

  send(data: string | ArrayBuffer): void {
    if (typeof data === 'string') {
      const parsed = JSON.parse(data) as Record<string, unknown>;
      this.sentJson.push(parsed);
      this.onClientJson(parsed);
    }
  }

  close(code = 1000, reason = ''): void {
    this.readyState = SyntheticWebSocket.CLOSED;
    this.onclose?.({ code, reason } as CloseEvent);
  }

  receiveJson(obj: Record<string, unknown>): void {
    this.onmessage?.({ data: JSON.stringify(obj) } as MessageEvent);
  }

  receiveBinary(buf: ArrayBuffer): void {
    this.onmessage?.({ data: buf } as MessageEvent);
  }

  controls(type: string): Array<Record<string, unknown>> {
    return this.sentJson.filter((m) => m.type === type);
  }
}

function makeUpdate(over: Partial<VoiceProactiveUpdate> = {}): VoiceProactiveUpdate {
  return {
    id: 'upd-unlock-1',
    owner_user_id: 'user-1',
    source_key: 'message:msg-unlock-1',
    source_message_id: 'msg-unlock-1',
    source_conversation_id: 'dm:agent:agent-build:user:user-1',
    project_id: 'proj-atlas',
    sender_agent_id: 'agent-build',
    sender_agent_slug: 'Build',
    project_slug: 'Atlas',
    category: 'blocker',
    topic_revision: 1,
    topic_state: 'open',
    summary: 'Suspended output recovery test update.',
    delivery_status: 'catch_up',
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
 * Synthetic Hub modeling exact `HandleActivityUpdate`, `HandleAppReadiness`,
 * and `PlayPendingManual` invariants:
 * - `HandleAppReadiness` can clear `audioReady = false` but never sets `true`.
 * - Positive `app.readiness` stamps `lastReadinessMs` only when `visible && audioReady`.
 * - Optionally delays inbound WS readiness frames to test WS-vs-HTTP arrival races.
 */
class SyntheticUnlockHub {
  prefs: VoiceProactivePreferences;
  device: VoiceDevicePermission;
  updates: VoiceProactiveUpdate[];
  cursorSeq = 20;
  sessionId = 'vs_unlock_1';
  epoch = 1;
  leaseOwner = true;
  leaseGeneration = 1;
  playbackGenSeq = 10;
  playbackIdSeq = 1;
  socket: SyntheticWebSocket | null = null;
  wsConnectCount = 0;
  actionPostRequests: Array<{ id: string; body: PostUpdateActionRequest }> = [];
  receivedAcks: PlaybackAckMessage[] = [];
  receivedWireFrames: Array<Record<string, unknown>> = [];
  playbackStarts: Array<{
    kind: string;
    updateId: string;
    playbackId: string;
    generation: number;
  }> = [];
  refusedReasons: string[] = [];

  visible = true;
  audioReady = true;
  lastReadinessMs: number | null = null;
  delayNextReadinessFrames = false;
  grantProactiveCapability = true;
  grantAppReadinessCapability = true;
  grantAppReadinessAckCapability = true;
  private delayedWsFrames: Array<Record<string, unknown>> = [];
  private activeUpdatePlayback = new Map<string, { updateId: string; generation: number }>();

  constructor(updates: VoiceProactiveUpdate[], opts?: { allowAnnouncements?: boolean }) {
    this.updates = [...updates];
    const allowAnnouncements = opts?.allowAnnouncements ?? false;
    this.prefs = {
      owner_user_id: 'user-1',
      enabled: true,
      delivery_mode: allowAnnouncements ? 'speak_when_free' : 'cards_only',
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
    };
    this.device = {
      owner_user_id: 'user-1',
      installation_id: 'vi_unlock_test',
      device_label: 'This device',
      allow_announcements: allowAnnouncements,
      muted: false,
      revision: 1,
      updated_at: NOW,
    };
  }

  emitSseWake(detail: VoiceProactiveWakeDetail): void {
    stateManager.dispatchEvent(
      new CustomEvent('voice-proactive-wake', { detail: { data: detail } })
    );
  }

  flushDelayedReadinessFrames(): void {
    const frames = this.delayedWsFrames.splice(0, this.delayedWsFrames.length);
    for (const msg of frames) {
      this.processClientWsMessage(msg);
    }
  }

  private processClientWsMessage(msg: Record<string, unknown>): void {
    if (msg.type === 'activity.update' && Number(msg.epoch ?? 0) === this.epoch) {
      if (typeof msg.visible === 'boolean') this.visible = msg.visible;
      if (typeof msg.audio_ready === 'boolean') this.audioReady = msg.audio_ready;
      if (!this.visible || !this.audioReady) {
        this.lastReadinessMs = null;
      }
      return;
    }

    if (msg.type === 'app.readiness' && Number(msg.epoch ?? 0) === this.epoch) {
      const vis = Boolean(msg.visible);
      const aud = Boolean(msg.audio_ready);
      const mic = typeof msg.mic_state === 'string' ? msg.mic_state : '';
      if (!vis) this.visible = false;
      if (!aud) this.audioReady = false;
      if (!this.visible || !this.audioReady) {
        this.lastReadinessMs = null;
      }
      if (vis && aud && mic === 'mic_off' && this.visible && this.audioReady) {
        this.lastReadinessMs = Date.now();
      }
      if (typeof msg.seq === 'number' && msg.seq >= 1 && this.socket) {
        this.socket.receiveJson({
          v: 1,
          type: 'app.readiness.ack',
          epoch: this.epoch,
          seq: msg.seq,
          ready: this.visible && this.audioReady && this.lastReadinessMs !== null,
        });
      }
      return;
    }

    if (msg.type === 'playback.ack') {
      const ack = msg as unknown as PlaybackAckMessage;
      this.receivedAcks.push(ack);
      const active = this.activeUpdatePlayback.get(ack.playback_id);
      if (active && active.generation === ack.generation) {
        if (ack.status === 'completed' || ack.status === 'interrupted') {
          this.activeUpdatePlayback.delete(ack.playback_id);
          this.settleUpdate(active.updateId, ack.status === 'completed' ? 'spoken' : 'interrupted');
        }
      }
    }
  }

  createWsFactory(): (url: string, protocols: string[]) => WebSocket {
    return (): WebSocket => {
      this.wsConnectCount++;
      const sock = new SyntheticWebSocket((msg) => {
        this.receivedWireFrames.push(msg);
        if (
          this.delayNextReadinessFrames &&
          (msg.type === 'activity.update' || msg.type === 'app.readiness')
        ) {
          this.delayedWsFrames.push(msg);
          return;
        }
        this.processClientWsMessage(msg);
      });
      this.socket = sock;
      queueMicrotask(() => {
        if (sock.readyState !== SyntheticWebSocket.OPEN) return;
        sock.onopen?.(new Event('open'));
        sock.receiveJson({
          v: 1,
          type: 'session.ready',
          session_id: this.sessionId,
          epoch: this.epoch,
          audio: { ...defaultAudioFormat(), frame_duration_ms: 20 },
          credit_window_frames: 64,
          idle_timeout_ms: 300_000,
          pending_count: this.updates.length,
          reconciled: true,
          capabilities: [
            'continuity',
            ...(this.grantProactiveCapability ? ['proactive'] : []),
            ...(this.grantAppReadinessCapability ? ['app_readiness_v1'] : []),
            ...(this.grantAppReadinessCapability && this.grantAppReadinessAckCapability
              ? ['app_readiness_ack_v1']
              : []),
            'play_retry_v1',
          ],
          play_retry_v1: true,
          continuation_id: 'vc_unlock_1',
          playback_owner: this.leaseOwner,
          playback_lease_generation: this.leaseGeneration,
        });
      });
      return sock as unknown as WebSocket;
    };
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

  private emitRefused(
    updateId: string,
    committedRevision: number,
    req: PostUpdateActionRequest,
    reason: string
  ): void {
    this.refusedReasons.push(reason);
    this.emitSseWake({
      kind: 'update_changed',
      action: 'play_refused',
      update_id: updateId,
      revision: committedRevision,
      reason,
      installation_id: req.installation_id,
      device_id: req.device_id,
      session_id: req.session_id,
      session_epoch: req.session_epoch,
      lease_generation: req.lease_generation,
      cursor_seq: this.cursorSeq,
    });
  }

  private dispatchManualUpdatePlayback(
    updateId: string,
    committedRevision: number,
    req: PostUpdateActionRequest
  ): void {
    const idx = this.updates.findIndex((u) => u.id === updateId);
    if (idx === -1 || !this.socket) return;

    if (!this.visible) {
      this.emitRefused(updateId, committedRevision, req, 'not_visible');
      return;
    }
    if (!this.audioReady) {
      this.emitRefused(updateId, committedRevision, req, 'not_audio_ready');
      return;
    }
    if (
      this.grantAppReadinessCapability &&
      (this.lastReadinessMs === null || Date.now() - this.lastReadinessMs > READINESS_TTL_MS)
    ) {
      this.emitRefused(updateId, committedRevision, req, 'readiness_stale');
      return;
    }
    if (!this.leaseOwner || req.lease_generation !== this.leaseGeneration) {
      this.emitRefused(updateId, committedRevision, req, 'lease_not_owner');
      return;
    }

    const claimed: VoiceProactiveUpdate = {
      ...this.updates[idx],
      delivery_status: 'claiming',
      attempt_state: 'started',
      claimed_lease_gen: this.leaseGeneration,
      revision: this.updates[idx].revision + 1,
      cursor_seq: ++this.cursorSeq,
      updated_at: NOW,
    };
    this.updates[idx] = claimed;
    this.emitSseWake({ kind: 'update_changed', cursor_seq: claimed.cursor_seq });

    const generation = this.playbackGenSeq++;
    const playbackId = `pb_proactive_unlock_${this.playbackIdSeq++}`;
    this.activeUpdatePlayback.set(playbackId, { updateId, generation });
    this.playbackStarts.push({ kind: 'proactive_update', updateId, playbackId, generation });

    this.socket.receiveJson({
      v: 1,
      type: 'playback.start',
      epoch: this.epoch,
      playback_id: playbackId,
      stream_id: 1,
      generation,
      message_ids: [updateId],
      kind: 'proactive_update',
      audio: { ...defaultAudioFormat(), frame_duration_ms: 20 },
      total_frames: 2,
      start_seq: 0,
    });
    for (let seq = 0; seq < 2; seq++) {
      this.socket.receiveBinary(
        encodeAudioFrame({
          version: VOICE_PROTOCOL_VERSION,
          kind: FrameKind.Playback,
          flags: FrameFlags.None,
          streamId: 1,
          epoch: this.epoch,
          generation,
          sequence: seq,
          payload: makeNonzeroPcm(),
        })
      );
    }
    this.socket.receiveJson({
      v: 1,
      type: 'playback.end',
      epoch: this.epoch,
      playback_id: playbackId,
      generation,
      reason: 'generated',
      last_sent_seq: 1,
    });
  }

  readonly fetch = (input: string | URL | Request, init?: RequestInit): Promise<Response> => {
    const rawUrl =
      typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
    const url = new URL(rawUrl, 'http://localhost:8080');
    const path = url.pathname;
    const method = (init?.method ?? 'GET').toUpperCase();

    if (path === '/api/v1/voice/continuity' && method === 'GET') {
      return Promise.resolve(
        jsonResponse({
          degraded: false,
          verified: true,
          playback_lease: {
            owner: this.leaseOwner,
            active_elsewhere: false,
            generation: this.leaseGeneration,
          },
        })
      );
    }
    if (path === '/api/v1/voice/proactive/preferences' && method === 'GET') {
      return Promise.resolve(jsonResponse(this.prefs));
    }
    if (path.startsWith('/api/v1/voice/proactive/devices/') && method === 'GET') {
      return Promise.resolve(jsonResponse(this.device));
    }
    if (path === '/api/v1/voice/updates' && method === 'GET') {
      const cursor = Number(url.searchParams.get('cursor') ?? '0');
      const filtered = this.updates
        .filter((u) => cursor === 0 || u.cursor_seq > cursor)
        .sort((a, b) => a.cursor_seq - b.cursor_seq);
      const nextCursor = filtered.reduce((m, u) => Math.max(m, u.cursor_seq), cursor);
      return Promise.resolve(
        jsonResponse({
          updates: filtered,
          next_cursor: nextCursor,
          server_time: NOW,
          unread_pending_count: this.updates.filter((u) => u.delivery_status === 'catch_up').length,
        })
      );
    }
    const actionMatch = /^\/api\/v1\/voice\/updates\/([^/]+)\/action$/.exec(path);
    if (actionMatch && method === 'POST') {
      const id = decodeURIComponent(actionMatch[1]);
      const rawBody = typeof init?.body === 'string' ? init.body : '{}';
      const body = JSON.parse(rawBody) as PostUpdateActionRequest;
      this.actionPostRequests.push({ id, body });
      const idx = this.updates.findIndex((u) => u.id === id);
      if (idx === -1) return Promise.resolve(jsonResponse({ error: { code: 'not_found' } }, 404));
      const prev = this.updates[idx];
      if (body.expected_revision !== prev.revision) {
        return Promise.resolve(jsonResponse({ error: { code: 'revision_conflict' } }, 409));
      }
      const next: VoiceProactiveUpdate = {
        ...prev,
        ...(body.action === 'dismiss' ? { delivery_status: 'dismissed' as const } : {}),
        acted_on_at: NOW,
        revision: prev.revision + 1,
        cursor_seq: ++this.cursorSeq,
        updated_at: NOW,
      };
      this.updates[idx] = next;
      if (body.action === 'play') {
        queueMicrotask(() => {
          this.dispatchManualUpdatePlayback(id, next.revision, body);
        });
      }
      return Promise.resolve(jsonResponse({ update: next }));
    }
    return Promise.resolve(jsonResponse({}));
  };
}

async function flushMicrotasks(rounds = 14): Promise<void> {
  for (let i = 0; i < rounds; i++) {
    await Promise.resolve();
  }
}

function setVisibility(state: 'visible' | 'hidden'): void {
  Object.defineProperty(document, 'visibilityState', {
    configurable: true,
    value: state,
  });
}

function playButton(panel: ScionVoiceUpdatesPanel, updateId: string): HTMLButtonElement | null {
  return panel.renderRoot.querySelector<HTMLButtonElement>(`[data-action-play="${updateId}"]`);
}

function statusBadgeText(panel: ScionVoiceUpdatesPanel, updateId: string): string {
  return (
    panel.renderRoot
      .querySelector(`[data-update-card="${updateId}"] [data-update-status-badge]`)
      ?.textContent?.trim() ?? ''
  );
}

function playNoticeText(panel: ScionVoiceUpdatesPanel, updateId: string): string {
  return (
    panel.renderRoot
      .querySelector(`[data-update-card="${updateId}"] [data-play-notice]`)
      ?.textContent?.trim() ?? ''
  );
}

describe('ScionVoiceUpdatesPanel suspended audio output unlock (ptone/scion#13204)', () => {
  let originalFetch: typeof globalThis.fetch;

  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-12-29T04:15:00Z'));
    originalFetch = globalThis.fetch;
    setVisibility('visible');
    resetVoiceProactiveStoreForTests();
  });

  afterEach(() => {
    globalThis.fetch = originalFetch;
    document.body.innerHTML = '';
    setVisibility('visible');
    resetVoiceProactiveStoreForTests();
    vi.useRealTimers();
  });

  async function mountHarness(
    updates: VoiceProactiveUpdate[],
    opts?: {
      allowAnnouncements?: boolean;
      unlockTimeoutMs?: number;
      grantAppReadinessCapability?: boolean;
    }
  ) {
    const hub = new SyntheticUnlockHub(updates, { allowAnnouncements: opts?.allowAnnouncements });
    if (opts?.grantAppReadinessCapability !== undefined) {
      hub.grantAppReadinessCapability = opts.grantAppReadinessCapability;
    }
    globalThis.fetch = vi.fn(hub.fetch) as unknown as typeof globalThis.fetch;

    const audioEngine = new ControllableUnlockAudioEngine();
    const controller = new VoiceController({
      audioEngine,
      continuityStorage: new VoiceContinuityStorage({
        localStorage: new MemoryStorage(),
        sessionStorage: new MemoryStorage(),
      }),
      wsOptions: {
        wsFactory: hub.createWsFactory(),
        tokenProvider: () => 'tok_unlock_test',
        urlProvider: () => 'ws://localhost:8080/api/v1/voice/ws',
      },
    });

    await controller.connect({ claimPlayback: true });
    await flushMicrotasks();

    const store = new VoiceProactiveStore();
    const panel = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
    panel.store = store;
    panel.manualPlayController = controller as unknown as VoiceManualPlayControllerSeam;
    if (opts?.unlockTimeoutMs !== undefined) {
      panel.manualPlayUnlockTimeoutMs = opts.unlockTimeoutMs;
    }
    document.body.appendChild(panel);
    await flushMicrotasks(14);
    await panel.updateComplete;

    return { hub, audioEngine, controller, store, panel };
  }

  it('M1 (suspended AudioContext, auto-announcements OFF): resumes -> activity.update before app.readiness -> 1 Play -> spoken', async () => {
    const { hub, audioEngine, panel } = await mountHarness([makeUpdate({ id: 'upd-m1' })], {
      allowAnnouncements: false,
    });

    audioEngine.triggerOutputInterruption();
    vi.advanceTimersByTime(25_000);
    await flushMicrotasks();
    expect(hub.audioReady).toBe(false);
    expect(hub.lastReadinessMs).toBeNull();

    const framesBefore = hub.receivedWireFrames.length;
    const claimsBefore = hub.socket!.controls('playback.claim').length;

    playButton(panel, 'upd-m1')!.click();
    await flushMicrotasks(40);
    await panel.updateComplete;

    expect(audioEngine.resumeCalls).toBe(1);
    expect(audioEngine.isOutputRunning()).toBe(true);
    expect(audioEngine.micAcquireCalls).toBe(0);
    expect(hub.socket!.controls('playback.claim').length).toBe(claimsBefore);

    const newFrames = hub.receivedWireFrames.slice(framesBefore);
    const actIdx = newFrames.findIndex(
      (f) => f.type === 'activity.update' && f.audio_ready === true && f.visible === true
    );
    const readyIdx = newFrames.findIndex(
      (f) =>
        f.type === 'app.readiness' &&
        f.audio_ready === true &&
        f.visible === true &&
        f.mic_state === 'mic_off'
    );
    expect(actIdx).toBeGreaterThanOrEqual(0);
    expect(readyIdx).toBeGreaterThan(actIdx);

    expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(1);
    expect(hub.refusedReasons).toEqual([]);
    expect(statusBadgeText(panel, 'upd-m1')).toBe('Played');
    expect(playNoticeText(panel, 'upd-m1')).toBe('');
  });

  it('M2 (rejected, still-suspended, and timed-out never-resolving unlock): 0 Play, 0 false readiness, lock released, late completion ignored, honest copy', async () => {
    const { hub, audioEngine, panel } = await mountHarness([makeUpdate({ id: 'upd-m2' })], {
      unlockTimeoutMs: 500,
    });

    // (a) resume() rejects with NotAllowedError
    audioEngine.triggerOutputInterruption();
    audioEngine.resumeImpl = () =>
      Promise.reject(new DOMException('Autoplay blocked', 'NotAllowedError'));
    let framesBefore = hub.receivedWireFrames.length;
    const claimsBefore = hub.socket!.controls('playback.claim').length;

    playButton(panel, 'upd-m2')!.click();
    await flushMicrotasks(16);
    await panel.updateComplete;

    expect(hub.actionPostRequests).toHaveLength(0);
    expect(hub.audioReady).toBe(false);
    expect(hub.lastReadinessMs).toBeNull();
    expect(
      hub.receivedWireFrames
        .slice(framesBefore)
        .filter(
          (f) =>
            (f.type === 'activity.update' || f.type === 'app.readiness') && f.audio_ready === true
        )
    ).toHaveLength(0);
    expect(playNoticeText(panel, 'upd-m2')).toBe(AUDIO_UNLOCK_FAILED_COPY);
    expect(playNoticeText(panel, 'upd-m2')).not.toContain('Listen here');
    expect(playNoticeText(panel, 'upd-m2')).not.toBe(AUDIO_UNAVAILABLE_COPY);
    expect(playButton(panel, 'upd-m2')!.disabled).toBe(false);

    // (b) resume() resolves while AudioContext stays suspended
    audioEngine.resumeImpl = () => {
      audioEngine.outputRunning = false;
      return Promise.resolve(false);
    };
    framesBefore = hub.receivedWireFrames.length;

    playButton(panel, 'upd-m2')!.click();
    await flushMicrotasks(16);
    await panel.updateComplete;

    expect(hub.actionPostRequests).toHaveLength(0);
    expect(
      hub.receivedWireFrames
        .slice(framesBefore)
        .filter(
          (f) =>
            (f.type === 'activity.update' || f.type === 'app.readiness') && f.audio_ready === true
        )
    ).toHaveLength(0);
    expect(playButton(panel, 'upd-m2')!.disabled).toBe(false);

    // (c) never-resolving resume() times out, releases lock, ignores late resolution
    const neverResolving = createDeferred<boolean>();
    audioEngine.resumeImpl = () => neverResolving.promise;
    framesBefore = hub.receivedWireFrames.length;

    playButton(panel, 'upd-m2')!.click();
    await flushMicrotasks(4);
    await panel.updateComplete;
    expect(playButton(panel, 'upd-m2')!.disabled).toBe(true);

    vi.advanceTimersByTime(500);
    await flushMicrotasks(16);
    await panel.updateComplete;

    expect(playButton(panel, 'upd-m2')!.disabled).toBe(false);
    expect(playNoticeText(panel, 'upd-m2')).toBe(AUDIO_UNLOCK_FAILED_COPY);
    expect(hub.actionPostRequests).toHaveLength(0);
    expect(hub.audioReady).toBe(false);

    // Late resolution MUST be completely ignored (no Play, no readiness sync, no state mutation)
    audioEngine.outputRunning = true;
    neverResolving.resolve(true);
    await flushMicrotasks(20);
    await panel.updateComplete;

    expect(hub.actionPostRequests).toHaveLength(0);
    expect(hub.audioReady).toBe(false);
    expect(
      hub.receivedWireFrames
        .slice(framesBefore)
        .filter(
          (f) =>
            (f.type === 'activity.update' || f.type === 'app.readiness') && f.audio_ready === true
        )
    ).toHaveLength(0);

    // No automatic retry across +15s
    vi.advanceTimersByTime(15_000);
    await flushMicrotasks(20);
    await panel.updateComplete;

    expect(hub.actionPostRequests).toHaveLength(0);
    expect(hub.audioReady).toBe(false);
    expect(
      hub.receivedWireFrames
        .slice(framesBefore)
        .filter((f) => f.type === 'activity.update' && f.audio_ready === true)
    ).toHaveLength(0);
    expect(audioEngine.micAcquireCalls).toBe(0);
    expect(hub.socket!.controls('playback.claim').length).toBe(claimsBefore);

    // Fresh explicit retry succeeds cleanly now that output is running
    playButton(panel, 'upd-m2')!.click();
    await flushMicrotasks(40);
    await panel.updateComplete;
    expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(1);
    expect(statusBadgeText(panel, 'upd-m2')).toBe('Played');
  });

  it('M3 (hidden tab): blocks pre-hidden (0 resume) and hidden mid-resume (0 Play, 0 false readiness)', async () => {
    const { hub, audioEngine, panel } = await mountHarness([makeUpdate({ id: 'upd-m3' })]);
    audioEngine.triggerOutputInterruption();
    const framesBefore = hub.receivedWireFrames.length;
    const claimsBefore = hub.socket!.controls('playback.claim').length;

    // Pre-hidden: never even touches resumePlaybackOutput()
    setVisibility('hidden');
    playButton(panel, 'upd-m3')!.click();
    await flushMicrotasks(16);
    await panel.updateComplete;
    expect(audioEngine.resumeCalls).toBe(0);
    expect(hub.actionPostRequests).toHaveLength(0);

    // Hidden mid-resume: aborts post-await
    setVisibility('visible');
    const deferred = createDeferred<boolean>();
    audioEngine.resumeImpl = () => deferred.promise;

    playButton(panel, 'upd-m3')!.click();
    await flushMicrotasks(4);
    expect(audioEngine.resumeCalls).toBe(1);

    setVisibility('hidden');
    audioEngine.outputRunning = true;
    deferred.resolve(true);
    await flushMicrotasks(16);
    await panel.updateComplete;

    expect(hub.actionPostRequests).toHaveLength(0);
    expect(hub.audioReady).toBe(false);
    expect(
      hub.receivedWireFrames
        .slice(framesBefore)
        .filter(
          (f) =>
            (f.type === 'activity.update' || f.type === 'app.readiness') && f.audio_ready === true
        )
    ).toHaveLength(0);
    expect(audioEngine.micAcquireCalls).toBe(0);
    expect(hub.socket!.controls('playback.claim').length).toBe(claimsBefore);
  });

  it('M4 (expired authorization 4401): blocks mid-resume and pre-existing 4401 with 0 connect() and 0 Play', async () => {
    const { hub, audioEngine, panel } = await mountHarness([makeUpdate({ id: 'upd-m4' })]);
    audioEngine.triggerOutputInterruption();
    const connectCountBefore = hub.wsConnectCount;
    const framesBefore = hub.receivedWireFrames.length;

    // 4401 mid-resume
    const deferred = createDeferred<boolean>();
    audioEngine.resumeImpl = () => deferred.promise;
    playButton(panel, 'upd-m4')!.click();
    await flushMicrotasks(4);
    expect(audioEngine.resumeCalls).toBe(1);

    hub.socket!.close(4401, 'unauthorized');
    await flushMicrotasks(4);
    audioEngine.outputRunning = true;
    deferred.resolve(true);
    await flushMicrotasks(16);
    await panel.updateComplete;

    expect(playNoticeText(panel, 'upd-m4')).toBe(RECONNECT_PREFLIGHT_COPY);
    expect(hub.actionPostRequests).toHaveLength(0);
    expect(hub.wsConnectCount).toBe(connectCountBefore);

    // Pre-existing 4401: refuses before touching resumePlaybackOutput()
    audioEngine.outputRunning = false;
    playButton(panel, 'upd-m4')!.click();
    await flushMicrotasks(16);
    await panel.updateComplete;

    expect(audioEngine.resumeCalls).toBe(1);
    expect(playNoticeText(panel, 'upd-m4')).toBe(RECONNECT_PREFLIGHT_COPY);
    expect(hub.actionPostRequests).toHaveLength(0);
    expect(hub.wsConnectCount).toBe(connectCountBefore);
    expect(
      hub.receivedWireFrames
        .slice(framesBefore)
        .filter(
          (f) =>
            (f.type === 'activity.update' || f.type === 'app.readiness') && f.audio_ready === true
        )
    ).toHaveLength(0);
    expect(audioEngine.micAcquireCalls).toBe(0);
  });

  it('M5 (changed lease during resume): aborts on generation bump (no "Listen here" while owner) and on lease loss', async () => {
    const { hub, audioEngine, panel } = await mountHarness([makeUpdate({ id: 'upd-m5' })]);
    audioEngine.triggerOutputInterruption();
    const framesBefore = hub.receivedWireFrames.length;
    const claimsBefore = hub.socket!.controls('playback.claim').length;

    // (a) Generation bump 1 -> 2 while STILL owner: must NOT mention "Listen here"
    const genDeferred = createDeferred<boolean>();
    audioEngine.resumeImpl = () => genDeferred.promise;

    playButton(panel, 'upd-m5')!.click();
    await flushMicrotasks(4);

    hub.leaseGeneration = 2;
    hub.socket!.receiveJson({
      v: 1,
      type: 'playback.lease',
      epoch: hub.epoch,
      owner: true,
      active_elsewhere: false,
      generation: 2,
    });
    await flushMicrotasks(4);
    audioEngine.outputRunning = true;
    genDeferred.resolve(true);
    await flushMicrotasks(16);
    await panel.updateComplete;

    expect(hub.actionPostRequests).toHaveLength(0);
    expect(playNoticeText(panel, 'upd-m5')).toBe(LEASE_CHANGED_STILL_OWNER_COPY);
    expect(playNoticeText(panel, 'upd-m5')).not.toContain('Listen here');
    expect(playButton(panel, 'upd-m5')!.disabled).toBe(false);
    expect(hub.socket!.controls('playback.claim').length).toBe(claimsBefore);

    // (b) Lease lost (owner: false) mid-resume
    audioEngine.triggerOutputInterruption();
    const lostDeferred = createDeferred<boolean>();
    audioEngine.resumeImpl = () => lostDeferred.promise;

    playButton(panel, 'upd-m5')!.click();
    await flushMicrotasks(4);

    hub.leaseOwner = false;
    hub.leaseGeneration = 3;
    hub.socket!.receiveJson({
      v: 1,
      type: 'playback.lease',
      epoch: hub.epoch,
      owner: false,
      active_elsewhere: true,
      generation: 3,
    });
    await flushMicrotasks(4);
    audioEngine.outputRunning = true;
    lostDeferred.resolve(true);
    await flushMicrotasks(16);
    await panel.updateComplete;

    expect(hub.actionPostRequests).toHaveLength(0);
    expect(hub.audioReady).toBe(false);
    expect(
      hub.receivedWireFrames
        .slice(framesBefore)
        .filter(
          (f) =>
            (f.type === 'activity.update' || f.type === 'app.readiness') && f.audio_ready === true
        )
    ).toHaveLength(0);
    expect(hub.socket!.controls('playback.claim').length).toBe(claimsBefore);
    expect(audioEngine.micAcquireCalls).toBe(0);
  });

  it('M6 (healthy control + same-card double-click + cross-card concurrent tap guard)', async () => {
    const { hub, audioEngine, panel } = await mountHarness([
      makeUpdate({ id: 'upd-m6-a', cursor_seq: 10 }),
      makeUpdate({ id: 'upd-m6-b', cursor_seq: 11, source_key: 'message:msg-unlock-2' }),
    ]);

    // (a) Healthy control: already running -> 0 resume(), 0 extra activity.update, 1 Play -> spoken
    const activityBefore = hub.socket!.controls('activity.update').length;
    playButton(panel, 'upd-m6-a')!.click();
    await flushMicrotasks(20);
    await panel.updateComplete;

    expect(audioEngine.resumeCalls).toBe(0);
    expect(hub.socket!.controls('activity.update').length).toBe(activityBefore);
    expect(hub.actionPostRequests.filter((r) => r.id === 'upd-m6-a')).toHaveLength(1);
    expect(statusBadgeText(panel, 'upd-m6-a')).toBe('Played');

    // (b) Same-card double-click AND cross-card concurrent tap during pending async resume
    audioEngine.triggerOutputInterruption();
    const deferred = createDeferred<boolean>();
    audioEngine.resumeImpl = () => deferred.promise;

    playButton(panel, 'upd-m6-b')!.click();
    await flushMicrotasks(2);
    await panel.updateComplete;

    // Both Card B and Card A Play buttons are disabled while unlock is pending
    expect(playButton(panel, 'upd-m6-b')!.disabled).toBe(true);
    expect(playButton(panel, 'upd-m6-a')!.disabled).toBe(true);

    // Even direct clicks / programmatic calls on same card AND other card are ignored
    playButton(panel, 'upd-m6-b')!.click();
    playButton(panel, 'upd-m6-a')!.click();
    const runManualPlay = (
      panel as unknown as { runManualPlay(u: VoiceProactiveUpdate): Promise<void> }
    ).runManualPlay.bind(panel);
    void runManualPlay(hub.updates[0]);
    void runManualPlay(hub.updates[1]);

    expect(audioEngine.resumeCalls).toBe(1);

    audioEngine.outputRunning = true;
    deferred.resolve(true);
    await flushMicrotasks(40);
    await panel.updateComplete;

    expect(audioEngine.resumeCalls).toBe(1);
    expect(hub.actionPostRequests.filter((r) => r.id === 'upd-m6-b')).toHaveLength(1);
    expect(hub.actionPostRequests.filter((r) => r.id === 'upd-m6-a')).toHaveLength(1);
    expect(statusBadgeText(panel, 'upd-m6-b')).toBe('Played');
  });

  it('respects active mic state without activating microphone or sending false mic_off readiness', async () => {
    const { hub, audioEngine, controller } = await mountHarness([makeUpdate({ id: 'upd-mic' })]);
    audioEngine.triggerOutputInterruption();

    // Simulate active mic state ('sending') without activating microphone.
    (controller as unknown as { micState: 'mic_off' | 'on_device' | 'sending' }).micState =
      'sending';

    const framesBefore = hub.receivedWireFrames.length;
    const res = await controller.prepareManualPlayOutput();
    expect(res.ok).toBe(true);
    expect(audioEngine.micAcquireCalls).toBe(0);

    const newFrames = hub.receivedWireFrames.slice(framesBefore);
    const activity = newFrames.find((f) => f.type === 'activity.update');
    expect(activity).toBeDefined();
    expect(activity!.presence).toBe('talking');
    expect(activity!.mic_state).toBe('sending');
    expect(activity!.audio_ready).toBe(true);

    // Must NOT emit false app.readiness(mic_state: 'mic_off') while mic is active
    expect(newFrames.filter((f) => f.type === 'app.readiness')).toHaveLength(0);
  });

  it('delayed WS readiness vs earlier HTTP (legacy without app_readiness_v1): honest refusal (0 auto-retry), then fresh explicit retry succeeds', async () => {
    const { hub, audioEngine, panel } = await mountHarness([makeUpdate({ id: 'upd-race' })], {
      grantAppReadinessCapability: false,
    });
    audioEngine.triggerOutputInterruption();
    hub.audioReady = false;
    vi.advanceTimersByTime(25_000);
    await flushMicrotasks();

    // Delay WS readiness frames so HTTP POST arrives at Hub first.
    hub.delayNextReadinessFrames = true;

    playButton(panel, 'upd-race')!.click();
    await flushMicrotasks(20);
    await panel.updateComplete;

    expect(hub.actionPostRequests).toHaveLength(1);
    expect(hub.refusedReasons).toEqual(['not_audio_ready']);
    expect(statusBadgeText(panel, 'upd-race')).not.toBe('Played');
    expect(playNoticeText(panel, 'upd-race')).toBe(
      'Keep this tab open and audio ready, then try again.'
    );
    expect(playButton(panel, 'upd-race')!.disabled).toBe(false);

    // WS frames now arrive at Hub; no automatic retry fires.
    hub.delayNextReadinessFrames = false;
    hub.flushDelayedReadinessFrames();
    vi.advanceTimersByTime(10_000);
    await flushMicrotasks(10);
    expect(hub.actionPostRequests).toHaveLength(1);

    // Fresh explicit Play tap succeeds immediately.
    playButton(panel, 'upd-race')!.click();
    await flushMicrotasks(20);
    await panel.updateComplete;
    expect(hub.actionPostRequests).toHaveLength(2);
    expect(statusBadgeText(panel, 'upd-race')).toBe('Played');
  });

  it('dismiss, card replacement (revision bump), and panel teardown mid-resume emit 0 stale Play POSTs', async () => {
    // (a) Dismiss mid-resume
    {
      const { hub, audioEngine, panel } = await mountHarness([makeUpdate({ id: 'upd-dismiss' })]);
      audioEngine.triggerOutputInterruption();
      const deferred = createDeferred<boolean>();
      audioEngine.resumeImpl = () => deferred.promise;

      playButton(panel, 'upd-dismiss')!.click();
      await flushMicrotasks(4);

      // Update becomes dismissed on Hub and arrives via SSE wake mid-resume
      hub.updates[0] = {
        ...hub.updates[0],
        delivery_status: 'dismissed',
        revision: 2,
        cursor_seq: ++hub.cursorSeq,
      };
      hub.emitSseWake({ kind: 'update_changed', cursor_seq: hub.cursorSeq });
      await flushMicrotasks(12);

      const framesBefore = hub.receivedWireFrames.length;
      audioEngine.outputRunning = true;
      deferred.resolve(true);
      await flushMicrotasks(16);
      await panel.updateComplete;

      expect(
        hub.receivedWireFrames
          .slice(framesBefore)
          .filter((f) => f.audio_ready === true)
          .map((f) => f.type)
      ).toEqual([]);
      expect(hub.audioReady).toBe(false);
      expect(hub.lastReadinessMs).toBeNull();
      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);
      panel.remove();
    }

    // (b) Card revision replaced mid-resume
    {
      const { hub, audioEngine, panel } = await mountHarness([makeUpdate({ id: 'upd-rev' })]);
      audioEngine.triggerOutputInterruption();
      const deferred = createDeferred<boolean>();
      audioEngine.resumeImpl = () => deferred.promise;

      playButton(panel, 'upd-rev')!.click();
      await flushMicrotasks(4);

      hub.updates[0] = {
        ...hub.updates[0],
        summary: 'Revised summary mid-resume.',
        revision: 2,
        cursor_seq: ++hub.cursorSeq,
      };
      hub.emitSseWake({ kind: 'update_changed', cursor_seq: hub.cursorSeq });
      await flushMicrotasks(12);

      const framesBefore = hub.receivedWireFrames.length;
      audioEngine.outputRunning = true;
      deferred.resolve(true);
      await flushMicrotasks(16);
      await panel.updateComplete;

      expect(
        hub.receivedWireFrames
          .slice(framesBefore)
          .filter((f) => f.audio_ready === true)
          .map((f) => f.type)
      ).toEqual([]);
      expect(hub.audioReady).toBe(false);
      expect(hub.lastReadinessMs).toBeNull();
      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);
      panel.remove();
    }

    // (c) Panel teardown mid-resume
    {
      const { hub, audioEngine, panel } = await mountHarness([makeUpdate({ id: 'upd-teardown' })]);
      audioEngine.triggerOutputInterruption();
      const deferred = createDeferred<boolean>();
      audioEngine.resumeImpl = () => deferred.promise;

      playButton(panel, 'upd-teardown')!.click();
      await flushMicrotasks(4);

      panel.remove();
      const framesBefore = hub.receivedWireFrames.length;
      audioEngine.outputRunning = true;
      deferred.resolve(true);
      await flushMicrotasks(16);

      expect(
        hub.receivedWireFrames
          .slice(framesBefore)
          .filter((f) => f.audio_ready === true)
          .map((f) => f.type)
      ).toEqual([]);
      expect(hub.audioReady).toBe(false);
      expect(hub.lastReadinessMs).toBeNull();
      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);
    }
  });

  it('muted device skips resumePlaybackOutput() before tap and aborts if muted mid-resume', async () => {
    const { hub, audioEngine, store, panel } = await mountHarness([makeUpdate({ id: 'upd-mute' })]);
    audioEngine.triggerOutputInterruption();

    // Pre-muted: 0 resumePlaybackOutput() calls, 0 Play POSTs
    hub.device = { ...hub.device, muted: true, revision: 2 };
    await store.hydrateDevicePermission();
    await flushMicrotasks(8);
    await panel.updateComplete;

    playButton(panel, 'upd-mute')!.click();
    await flushMicrotasks(12);
    await panel.updateComplete;
    expect(audioEngine.resumeCalls).toBe(0);
    expect(hub.actionPostRequests).toHaveLength(0);
    expect(playNoticeText(panel, 'upd-mute')).toBe('Muted on this device. Unmute to play.');

    // Unmuted on tap, muted mid-resume: 0 Play POSTs
    hub.device = { ...hub.device, muted: false, revision: 3 };
    await store.hydrateDevicePermission();
    await flushMicrotasks(8);
    await panel.updateComplete;

    const deferred = createDeferred<boolean>();
    audioEngine.resumeImpl = () => deferred.promise;
    playButton(panel, 'upd-mute')!.click();
    await flushMicrotasks(4);

    hub.device = { ...hub.device, muted: true, revision: 4 };
    await store.hydrateDevicePermission();
    await flushMicrotasks(8);

    const framesBefore = hub.receivedWireFrames.length;
    audioEngine.outputRunning = true;
    deferred.resolve(true);
    await flushMicrotasks(16);
    await panel.updateComplete;

    expect(
      hub.receivedWireFrames
        .slice(framesBefore)
        .filter((f) => f.audio_ready === true)
        .map((f) => f.type)
    ).toEqual([]);
    expect(hub.audioReady).toBe(false);
    expect(hub.lastReadinessMs).toBeNull();
    expect(hub.actionPostRequests).toHaveLength(0);
    expect(playNoticeText(panel, 'upd-mute')).toBe('Muted on this device. Unmute to play.');
  });

  it('refuses manual Play when proactive capability is not granted for both running output and minimal engines', async () => {
    // (a) Running output with proactive omitted from session.ready
    {
      const hub = new SyntheticUnlockHub([makeUpdate({ id: 'upd-no-proactive-running' })]);
      hub.grantProactiveCapability = false;
      globalThis.fetch = vi.fn(hub.fetch) as unknown as typeof globalThis.fetch;

      const audioEngine = new ControllableUnlockAudioEngine();
      audioEngine.outputRunning = true;
      const controller = new VoiceController({
        audioEngine,
        continuityStorage: new VoiceContinuityStorage({
          localStorage: new MemoryStorage(),
          sessionStorage: new MemoryStorage(),
        }),
        wsOptions: {
          wsFactory: hub.createWsFactory(),
          tokenProvider: () => 'tok_unlock_test',
          urlProvider: () => 'ws://localhost:8080/api/v1/voice/ws',
        },
      });

      await controller.connect({ claimPlayback: true });
      await flushMicrotasks();

      const store = new VoiceProactiveStore();
      const panel = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
      panel.store = store;
      panel.manualPlayController = controller as unknown as VoiceManualPlayControllerSeam;
      document.body.appendChild(panel);
      await flushMicrotasks(14);
      await panel.updateComplete;

      const framesBefore = hub.receivedWireFrames.length;
      const claimsBefore = hub.socket!.controls('playback.claim').length;

      playButton(panel, 'upd-no-proactive-running')!.click();
      await flushMicrotasks(16);
      await panel.updateComplete;

      expect(hub.actionPostRequests).toHaveLength(0);
      expect(audioEngine.resumeCalls).toBe(0);
      expect(audioEngine.micAcquireCalls).toBe(0);
      expect(hub.socket!.controls('playback.claim').length).toBe(claimsBefore);
      expect(
        hub.receivedWireFrames
          .slice(framesBefore)
          .filter((f) => f.type === 'activity.update' || f.type === 'app.readiness')
      ).toHaveLength(0);
      expect(playNoticeText(panel, 'upd-no-proactive-running')).toBe(
        'Proactive voice playback is not enabled for this account.'
      );
      panel.remove();
    }

    // (b) Minimal engine lacking optional isOutputRunning / resumePlaybackOutput
    {
      const hub = new SyntheticUnlockHub([makeUpdate({ id: 'upd-no-proactive-minimal' })]);
      hub.grantProactiveCapability = false;
      globalThis.fetch = vi.fn(hub.fetch) as unknown as typeof globalThis.fetch;

      let unlockCalls = 0;
      const minimalEngine: VoiceAudioEngine = {
        acquireMicrophone: () => Promise.reject(new Error('unused')),
        stopMediaStream: () => {},
        startCaptureWorklet: () => Promise.reject(new Error('unused')),
        enqueuePlaybackFrame: () => Promise.resolve(),
        flushPlayback: () => {},
        dispose: () => {},
        unlockPlayback: () => {
          unlockCalls++;
        },
      };
      const controller = new VoiceController({
        audioEngine: minimalEngine,
        continuityStorage: new VoiceContinuityStorage({
          localStorage: new MemoryStorage(),
          sessionStorage: new MemoryStorage(),
        }),
        wsOptions: {
          wsFactory: hub.createWsFactory(),
          tokenProvider: () => 'tok_unlock_test',
          urlProvider: () => 'ws://localhost:8080/api/v1/voice/ws',
        },
      });

      await controller.connect({ claimPlayback: true });
      await flushMicrotasks();

      const store = new VoiceProactiveStore();
      const panel = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
      panel.store = store;
      panel.manualPlayController = controller as unknown as VoiceManualPlayControllerSeam;
      document.body.appendChild(panel);
      await flushMicrotasks(14);
      await panel.updateComplete;

      const framesBefore = hub.receivedWireFrames.length;
      const claimsBefore = hub.socket!.controls('playback.claim').length;

      playButton(panel, 'upd-no-proactive-minimal')!.click();
      await flushMicrotasks(16);
      await panel.updateComplete;

      expect(hub.actionPostRequests).toHaveLength(0);
      expect(unlockCalls).toBe(1); // Only the initial connect({ claimPlayback: true }) unlock; 0 on refused Play
      expect(hub.socket!.controls('playback.claim').length).toBe(claimsBefore);
      expect(
        hub.receivedWireFrames
          .slice(framesBefore)
          .filter((f) => f.type === 'activity.update' || f.type === 'app.readiness')
      ).toHaveLength(0);
      expect(playNoticeText(panel, 'upd-no-proactive-minimal')).toBe(
        'Proactive voice playback is not enabled for this account.'
      );
      panel.remove();
    }
  });

  it('minimal engine (no isOutputRunning/resumePlaybackOutput) invokes unlockPlayback without false readiness and dispatches Play', async () => {
    const hub = new SyntheticUnlockHub([makeUpdate({ id: 'upd-minimal-ok' })]);
    globalThis.fetch = vi.fn(hub.fetch) as unknown as typeof globalThis.fetch;

    let unlockCalls = 0;
    const minimalEngine: VoiceAudioEngine = {
      acquireMicrophone: () => Promise.reject(new Error('unused')),
      stopMediaStream: () => {},
      startCaptureWorklet: () => Promise.reject(new Error('unused')),
      enqueuePlaybackFrame: () => Promise.resolve(),
      flushPlayback: () => {},
      dispose: () => {},
      unlockPlayback: () => {
        unlockCalls++;
      },
    };
    const controller = new VoiceController({
      audioEngine: minimalEngine,
      continuityStorage: new VoiceContinuityStorage({
        localStorage: new MemoryStorage(),
        sessionStorage: new MemoryStorage(),
      }),
      wsOptions: {
        wsFactory: hub.createWsFactory(),
        tokenProvider: () => 'tok_unlock_test',
        urlProvider: () => 'ws://localhost:8080/api/v1/voice/ws',
      },
    });

    await controller.connect({ claimPlayback: true });
    await flushMicrotasks();

    // Direct prepareManualPlayOutput on minimal engine: calls unlockPlayback once,
    // returns { ok: true, unlocked: false }, and emits 0 app.readiness frames.
    const unlocksBefore = unlockCalls;
    const framesBefore = hub.receivedWireFrames.length;
    const prep = await controller.prepareManualPlayOutput();
    expect(prep.ok).toBe(true);
    if (prep.ok) {
      expect(prep.unlocked).toBe(false);
    }
    expect(unlockCalls).toBe(unlocksBefore + 1);
    expect(
      hub.receivedWireFrames
        .slice(framesBefore)
        .filter(
          (f) =>
            f.type === 'app.readiness' || (f.type === 'activity.update' && f.audio_ready === true)
        )
    ).toHaveLength(0);

    // Panel Play on minimal engine with proactive granted takes synchronous fast-path and sends 1 POST.
    expect(controller.needsManualPlayOutputUnlock()).toBe(false);
    const store = new VoiceProactiveStore();
    const panel = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
    panel.store = store;
    panel.manualPlayController = controller as unknown as VoiceManualPlayControllerSeam;
    document.body.appendChild(panel);
    await flushMicrotasks(14);
    await panel.updateComplete;

    playButton(panel, 'upd-minimal-ok')!.click();
    expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(1);
    expect(
      hub.receivedWireFrames.slice(framesBefore).filter((f) => f.type === 'app.readiness')
    ).toHaveLength(0);
    panel.remove();
  });

  it('healthy running owner takes ordered readiness barrier under app_readiness_v1 and synchronous fast-path without it', async () => {
    // With app_readiness_v1 granted, running output runs prepareManualPlayOutput for ordered WS readiness ack.
    {
      const { hub, controller, panel } = await mountHarness([makeUpdate({ id: 'upd-ordered' })]);
      const prepSpy = vi.spyOn(controller, 'prepareManualPlayOutput');

      expect(controller.needsManualPlayOutputUnlock()).toBe(true);
      playButton(panel, 'upd-ordered')!.click();
      await flushMicrotasks(24);
      await panel.updateComplete;

      expect(prepSpy).toHaveBeenCalledTimes(1);
      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(1);
      expect(statusBadgeText(panel, 'upd-ordered')).toBe('Played');
      panel.remove();
    }

    // Without app_readiness_v1, healthy running output takes synchronous fast-path.
    {
      const { hub, controller, panel } = await mountHarness([makeUpdate({ id: 'upd-fastpath' })], {
        grantAppReadinessCapability: false,
      });

      const prepSpy = vi.spyOn(controller, 'prepareManualPlayOutput');
      expect(controller.needsManualPlayOutputUnlock()).toBe(false);
      playButton(panel, 'upd-fastpath')!.click();

      // POST is issued synchronously inside the click handler (before awaiting microtasks).
      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(1);
      expect(prepSpy).not.toHaveBeenCalled();

      await flushMicrotasks(20);
      await panel.updateComplete;
      expect(statusBadgeText(panel, 'upd-fastpath')).toBe('Played');
    }
  });

  it('needsManualPlayOutputUnlock returns true for every non-healthy gate condition', async () => {
    // With app_readiness_v1 granted, running mic_off output requires the ordered readiness barrier.
    {
      const { controller } = await mountHarness([makeUpdate({ id: 'upd-pred-ar' })]);
      expect(controller.needsManualPlayOutputUnlock()).toBe(true);
    }

    // Without app_readiness_v1, healthy running output is false and every non-healthy gate flips it true.
    const { hub, audioEngine, controller } = await mountHarness([makeUpdate({ id: 'upd-pred' })], {
      grantAppReadinessCapability: false,
    });
    expect(controller.needsManualPlayOutputUnlock()).toBe(false);

    // 1. Suspended output
    audioEngine.outputRunning = false;
    expect(controller.needsManualPlayOutputUnlock()).toBe(true);
    audioEngine.outputRunning = true;
    expect(controller.needsManualPlayOutputUnlock()).toBe(false);

    // 2. Hidden tab
    setVisibility('hidden');
    expect(controller.needsManualPlayOutputUnlock()).toBe(true);
    setVisibility('visible');
    expect(controller.needsManualPlayOutputUnlock()).toBe(false);

    // 3. awayWhileHidden
    (controller as unknown as { awayWhileHidden: boolean }).awayWhileHidden = true;
    expect(controller.needsManualPlayOutputUnlock()).toBe(true);
    (controller as unknown as { awayWhileHidden: boolean }).awayWhileHidden = false;
    expect(controller.needsManualPlayOutputUnlock()).toBe(false);

    // 4. hubAudioReadySyncNeeded (interruption cleared Hub audioReady even after local output recovers)
    audioEngine.triggerOutputInterruption();
    audioEngine.outputRunning = true;
    vi.advanceTimersByTime(6_000);
    expect(controller.needsManualPlayOutputUnlock()).toBe(true);
    await controller.prepareManualPlayOutput();
    expect(controller.needsManualPlayOutputUnlock()).toBe(false);

    // 5. reconnectNeedsPreflight (4401)
    hub.socket!.close(4401, 'unauthorized');
    await flushMicrotasks(4);
    expect(controller.needsManualPlayOutputUnlock()).toBe(true);

    // 6. proactiveGranted = false
    const hubNoProactive = new SyntheticUnlockHub([makeUpdate({ id: 'upd-pred-2' })]);
    hubNoProactive.grantProactiveCapability = false;
    const ctrlNoProactive = new VoiceController({
      audioEngine: new ControllableUnlockAudioEngine(),
      continuityStorage: new VoiceContinuityStorage({
        localStorage: new MemoryStorage(),
        sessionStorage: new MemoryStorage(),
      }),
      wsOptions: {
        wsFactory: hubNoProactive.createWsFactory(),
        tokenProvider: () => 'tok_unlock_test',
        urlProvider: () => 'ws://localhost:8080/api/v1/voice/ws',
      },
    });
    await ctrlNoProactive.connect({ claimPlayback: true });
    await flushMicrotasks();
    expect(ctrlNoProactive.needsManualPlayOutputUnlock()).toBe(true);
  });
});
