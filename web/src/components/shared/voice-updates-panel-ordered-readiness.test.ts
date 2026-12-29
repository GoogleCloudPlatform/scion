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
 * Deterministic ordered WS+HTTP output readiness tests for manual Play on
 * Updates cards (running and suspended audio output, stale lease, hidden tab,
 * mute, 4401 revocation, zero timed sleeps, zero duplicate Play).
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
import {
  BrowserVoiceAudioEngine,
  type VoiceAudioCaptureSession,
  type VoiceAudioEngine,
  type VoicePlaybackFrameOptions,
  type VoicePlaybackRenderedMeta,
} from '../../client/voice-audio.js';
import { VoiceContinuityStorage } from '../../client/voice-continuity-storage.js';
import { VoiceController } from '../../client/voice-controller.js';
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

const NOW = '2026-12-29T15:00:00Z';
const READINESS_TTL_MS = 15_000;
const AUDIO_UNLOCK_FAILED_TEXT =
  'Browser audio is paused in this tab. Check your browser or device audio settings, then select Play to try again.';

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

class ControllableAudioEngine implements VoiceAudioEngine {
  outputRunning = true;
  unlockCalls = 0;
  resumeCalls = 0;
  micAcquireCalls = 0;
  renderedFrameCount = 0;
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
    return Promise.reject(new Error('mic must never activate on Updates Play'));
  }
  stopMediaStream(_stream: MediaStream | null | undefined): void {}
  startCaptureWorklet(
    _stream: MediaStream,
    _format: AudioFormat,
    _onPcmFrame: (pcm: Uint8Array) => void
  ): Promise<VoiceAudioCaptureSession> {
    this.micAcquireCalls++;
    return Promise.reject(new Error('capture must never activate on Updates Play'));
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
    this.renderedFrameCount++;
    queueMicrotask(() => {
      onRendered(generation, seq, 0, {
        consumed: true,
        nonzero: true,
        isCue: Boolean(options?.isCue),
      });
    });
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
}

function makeUpdate(over: Partial<VoiceProactiveUpdate> = {}): VoiceProactiveUpdate {
  return {
    id: 'upd-readiness-1',
    owner_user_id: 'user-synth',
    source_key: 'message:msg-readiness-1',
    source_message_id: 'msg-readiness-1',
    source_conversation_id: 'dm:agent:agent-build:user:user-synth',
    project_id: 'proj-atlas',
    sender_agent_id: 'agent-build',
    sender_agent_slug: 'Build',
    project_slug: 'Atlas',
    category: 'completion',
    topic_revision: 1,
    topic_state: 'open',
    summary: 'Synthetic ordered readiness check.',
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

class SyntheticOrderedHub {
  prefs: VoiceProactivePreferences;
  device: VoiceDevicePermission;
  updates: VoiceProactiveUpdate[];
  cursorSeq = 20;
  sessionId = 'vs_readiness_1';
  epoch = 1;
  leaseOwner = true;
  leaseGeneration = 1;
  playbackGenSeq = 10;
  playbackIdSeq = 1;
  socket: SyntheticWebSocket | null = null;
  actionPostRequests: Array<{ id: string; body: PostUpdateActionRequest }> = [];
  listGetCount = 0;
  receivedWireFrames: Array<Record<string, unknown>> = [];
  refusedReasons: string[] = [];
  eventTimeline: string[] = [];

  visible = true;
  audioReady = true;
  lastReadinessMs: number | null = null;
  grantAppReadinessAckCapability = true;
  forceReadinessAckReady: boolean | null = null;
  delayNextReadinessFrames = false;
  private delayedWsFrames: Array<Record<string, unknown>> = [];
  private activeUpdatePlayback = new Map<string, { updateId: string; generation: number }>();

  constructor(updates: VoiceProactiveUpdate[]) {
    this.updates = [...updates];
    this.prefs = {
      owner_user_id: 'user-synth',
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
    };
    this.device = {
      owner_user_id: 'user-synth',
      installation_id: 'vi_readiness_test',
      device_label: 'This device',
      allow_announcements: false,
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

  queuedReadinessFrameCount(): number {
    return this.delayedWsFrames.length;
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
      this.eventTimeline.push(`hub:activity.update(audio_ready=${String(this.audioReady)})`);
      return;
    }
    if (msg.type === 'app.readiness' && Number(msg.epoch ?? 0) === this.epoch) {
      if (msg.seq !== undefined && !this.grantAppReadinessAckCapability) {
        // Model old 456ff015 Hub behavior: unknown field "seq" closes the WS with protocol error.
        this.socket?.close(1002, 'json: unknown field "seq"');
        return;
      }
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
        this.eventTimeline.push('hub:readiness_processed');
      }
      if (
        typeof msg.seq === 'number' &&
        msg.seq >= 1 &&
        this.grantAppReadinessAckCapability &&
        this.socket
      ) {
        const ready =
          this.forceReadinessAckReady !== null
            ? this.forceReadinessAckReady
            : this.visible && this.audioReady && this.lastReadinessMs !== null;
        this.socket.receiveJson({
          v: 1,
          type: 'app.readiness.ack',
          epoch: this.epoch,
          seq: msg.seq,
          ready,
        });
      }
      return;
    }
    if (msg.type === 'playback.ack') {
      const ack = msg as unknown as PlaybackAckMessage;
      const active = this.activeUpdatePlayback.get(ack.playback_id);
      if (active && active.generation === ack.generation) {
        if (ack.status === 'completed' || ack.status === 'interrupted') {
          this.activeUpdatePlayback.delete(ack.playback_id);
          const idx = this.updates.findIndex((u) => u.id === active.updateId);
          if (idx !== -1) {
            const prev = this.updates[idx];
            const next: VoiceProactiveUpdate = {
              ...prev,
              delivery_status: ack.status === 'completed' ? 'spoken' : 'interrupted',
              attempt_state: ack.status === 'completed' ? 'completed' : 'interrupted',
              revision: prev.revision + 1,
              cursor_seq: ++this.cursorSeq,
              updated_at: NOW,
            };
            this.updates[idx] = next;
            this.emitSseWake({ kind: 'update_changed', cursor_seq: next.cursor_seq });
          }
        }
      }
    }
  }

  createWsFactory(): (url: string, protocols: string[]) => WebSocket {
    return (): WebSocket => {
      const sock = new SyntheticWebSocket((msg) => {
        this.receivedWireFrames.push(msg);
        if (msg.type === 'activity.update') {
          this.eventTimeline.push(`ws:activity.update(audio_ready=${String(msg.audio_ready)})`);
        } else if (msg.type === 'app.readiness') {
          this.eventTimeline.push(`ws:app.readiness(audio_ready=${String(msg.audio_ready)})`);
        } else if (msg.type === 'playback.claim') {
          this.eventTimeline.push('ws:playback.claim');
        }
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
            'proactive',
            'app_readiness_v1',
            ...(this.grantAppReadinessAckCapability ? ['app_readiness_ack_v1'] : []),
            'play_retry_v1',
          ],
          play_retry_v1: true,
          continuation_id: 'vc_readiness_1',
          playback_owner: this.leaseOwner,
          playback_lease_generation: this.leaseGeneration,
        });
      });
      return sock as unknown as WebSocket;
    };
  }

  private emitRefused(
    updateId: string,
    committedRevision: number,
    req: PostUpdateActionRequest,
    reason: string
  ): void {
    this.refusedReasons.push(reason);
    this.eventTimeline.push(`hub:play_refused(${reason})`);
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

  private dispatchManualPlayback(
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
    if (this.lastReadinessMs === null || Date.now() - this.lastReadinessMs > READINESS_TTL_MS) {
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
    const playbackId = `pb_readiness_${this.playbackIdSeq++}`;
    this.activeUpdatePlayback.set(playbackId, { updateId, generation });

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

  installFetch(): void {
    vi.spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      const method = (init?.method ?? 'GET').toUpperCase();

      if (url.includes('/api/v1/voice/proactive/preferences') && method === 'GET') {
        return Promise.resolve(jsonResponse(this.prefs));
      }
      if (url.includes('/api/v1/voice/proactive/devices/') && method === 'GET') {
        return Promise.resolve(jsonResponse(this.device));
      }
      const actionMatch = url.match(/\/api\/v1\/voice\/updates\/([^/?]+)\/action$/);
      if (actionMatch && method === 'POST') {
        const id = decodeURIComponent(actionMatch[1]);
        const rawBody = typeof init?.body === 'string' ? init.body : '{}';
        const body = JSON.parse(rawBody) as PostUpdateActionRequest;
        this.actionPostRequests.push({ id, body });
        if (body.action === 'play') {
          this.eventTimeline.push(`http:post_play(${id})`);
        }
        const idx = this.updates.findIndex((u) => u.id === id);
        if (idx === -1) return Promise.resolve(jsonResponse({ error: { code: 'not_found' } }, 404));
        const existing = this.updates[idx];
        if (body.expected_revision !== existing.revision) {
          return Promise.resolve(
            new Response(
              '{"error":{"code":"revision_conflict","message":"update was modified concurrently; reload and retry"}}\n',
              { status: 409, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        const next: VoiceProactiveUpdate = {
          ...existing,
          revision: existing.revision + 1,
          cursor_seq: ++this.cursorSeq,
          updated_at: NOW,
        };
        this.updates[idx] = next;
        if (body.action === 'play') {
          queueMicrotask(() => this.dispatchManualPlayback(id, next.revision, body));
        }
        return Promise.resolve(jsonResponse({ update: next }));
      }
      if (url.includes('/api/v1/voice/updates') && method === 'GET') {
        this.listGetCount++;
        const parsed = new URL(url, 'http://localhost');
        const cursor = Number(parsed.searchParams.get('cursor') ?? '0');
        const list =
          cursor > 0 ? this.updates.filter((u) => u.cursor_seq > cursor) : [...this.updates];
        const nextCursor = list.reduce((m, u) => Math.max(m, u.cursor_seq), cursor);
        return Promise.resolve(
          jsonResponse({ updates: list, next_cursor: nextCursor, has_more: false })
        );
      }
      return Promise.resolve(jsonResponse({}));
    });
  }
}

async function flushMicrotasks(rounds = 12): Promise<void> {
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

function playButton(panel: ScionVoiceUpdatesPanel, id: string): HTMLButtonElement | null {
  return panel.renderRoot.querySelector<HTMLButtonElement>(`[data-action-play="${id}"]`);
}

function statusBadgeText(panel: ScionVoiceUpdatesPanel, id: string): string {
  return (
    panel.renderRoot
      .querySelector(`[data-update-card="${id}"] [data-update-status-badge]`)
      ?.textContent?.trim() ?? ''
  );
}

function playNoticeText(panel: ScionVoiceUpdatesPanel, id: string): string {
  return (
    panel.renderRoot
      .querySelector(`[data-update-card="${id}"] [data-play-notice]`)
      ?.textContent?.trim() ?? ''
  );
}

describe('voice-updates-panel ordered WS+HTTP output readiness', () => {
  let panels: ScionVoiceUpdatesPanel[] = [];
  let controllers: VoiceController[] = [];

  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(NOW));
    setVisibility('visible');
    resetVoiceProactiveStoreForTests();
    panels = [];
    controllers = [];
  });

  afterEach(() => {
    for (const p of panels) p.remove();
    for (const c of controllers) c.disconnect();
    panels = [];
    controllers = [];
    vi.restoreAllMocks();
    vi.useRealTimers();
    setVisibility('visible');
  });

  async function mountHarness(
    updates: VoiceProactiveUpdate[],
    opts?: { grantAppReadinessAckCapability?: boolean }
  ) {
    const hub = new SyntheticOrderedHub(updates);
    if (opts?.grantAppReadinessAckCapability !== undefined) {
      hub.grantAppReadinessAckCapability = opts.grantAppReadinessAckCapability;
    }
    hub.installFetch();
    const audioEngine = new ControllableAudioEngine();
    const controller = new VoiceController({
      audioEngine,
      continuityStorage: new VoiceContinuityStorage({
        localStorage: new MemoryStorage(),
        sessionStorage: new MemoryStorage(),
      }),
      wsOptions: {
        wsFactory: hub.createWsFactory(),
        tokenProvider: () => 'tok_readiness_test',
        urlProvider: () => 'ws://localhost:8080/api/v1/voice/ws',
      },
    });
    controllers.push(controller);
    await controller.connect({ claimPlayback: true });
    await flushMicrotasks();

    const store = new VoiceProactiveStore();
    const panel = document.createElement('scion-voice-updates-panel') as ScionVoiceUpdatesPanel;
    panel.store = store;
    panel.manualPlayController = controller as unknown as VoiceManualPlayControllerSeam;
    document.body.appendChild(panel);
    panels.push(panel);
    await flushMicrotasks(16);
    await panel.updateComplete;

    return { hub, audioEngine, controller, store, panel };
  }

  it('RED-1: running output with stale Hub readiness (> 15s TTL) orders WS app.readiness -> Hub ack -> HTTP Play POST with zero duplicate Play', async () => {
    const { hub, audioEngine, panel } = await mountHarness([
      makeUpdate({ id: 'upd-running-ordered' }),
    ]);
    expect(audioEngine.isOutputRunning()).toBe(true);
    expect(hub.lastReadinessMs).not.toBeNull();

    // Simulate browser timer throttling / OS sleep: Hub sees lastReadinessMs > 15s TTL
    // even though AudioContext is still running locally.
    hub.lastReadinessMs = Date.now() - (READINESS_TTL_MS + 2_000);
    hub.delayNextReadinessFrames = true;
    hub.eventTimeline = [];
    const framesBefore = hub.receivedWireFrames.length;

    // Rapid double-click must never emit duplicate Play POSTs.
    playButton(panel, 'upd-running-ordered')!.click();
    playButton(panel, 'upd-running-ordered')!.click();
    await flushMicrotasks(20);
    await panel.updateComplete;

    // (1) Client MUST emit a fresh positive WS app.readiness frame before Play POST.
    const newReadinessFrames = hub.receivedWireFrames
      .slice(framesBefore)
      .filter((f) => f.type === 'app.readiness' && f.audio_ready === true);
    expect(newReadinessFrames.length).toBeGreaterThanOrEqual(1);

    // (2) While WS readiness is held unacked in the deferred queue, HTTP Play MUST wait.
    expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);

    // (3) Once Hub processes/acks WS readiness, exactly 1 Play POST fires in strict order.
    hub.delayNextReadinessFrames = false;
    hub.flushDelayedReadinessFrames();
    await flushMicrotasks(24);
    await panel.updateComplete;

    const wsIdx = hub.eventTimeline.indexOf('ws:app.readiness(audio_ready=true)');
    const hubIdx = hub.eventTimeline.indexOf('hub:readiness_processed');
    const postIdx = hub.eventTimeline.indexOf('http:post_play(upd-running-ordered)');
    expect(wsIdx).toBeGreaterThanOrEqual(0);
    expect(hubIdx).toBeGreaterThan(wsIdx);
    expect(postIdx).toBeGreaterThan(hubIdx);
    expect(hub.refusedReasons).toEqual([]);
    expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(1);
    expect(audioEngine.micAcquireCalls).toBe(0);
    expect(statusBadgeText(panel, 'upd-running-ordered')).toBe('Played');
  });

  it('RED-2: suspended output orders deferred audio resume -> WS activity.update & app.readiness -> Hub ack -> HTTP Play POST with zero duplicate Play', async () => {
    const { hub, audioEngine, panel } = await mountHarness([
      makeUpdate({ id: 'upd-suspended-ordered' }),
    ]);

    // Suspend output -> Hub audioReady=false, lastReadinessMs=null.
    audioEngine.triggerOutputInterruption();
    expect(audioEngine.isOutputRunning()).toBe(false);
    expect(hub.audioReady).toBe(false);
    expect(hub.lastReadinessMs).toBeNull();

    // Deterministic deferred audio resume + deferred WS readiness queue (zero timed sleeps).
    const resumeDeferred = createDeferred<boolean>();
    audioEngine.resumeImpl = () => resumeDeferred.promise;
    hub.delayNextReadinessFrames = true;
    hub.eventTimeline = [];

    // Rapid double-click while resume is pending.
    playButton(panel, 'upd-suspended-ordered')!.click();
    playButton(panel, 'upd-suspended-ordered')!.click();
    await flushMicrotasks(12);
    await panel.updateComplete;

    // While audio resume is pending: 1 resume call, 0 positive WS frames, 0 Play POSTs.
    expect(audioEngine.resumeCalls).toBe(1);
    expect(hub.queuedReadinessFrameCount()).toBe(0);
    expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);

    // Resolve audio resume cleanly; WS readiness frames are now sent but held unacked.
    audioEngine.outputRunning = true;
    hub.eventTimeline.push('audio:resume_resolved');
    resumeDeferred.resolve(true);
    await flushMicrotasks(16);
    await panel.updateComplete;

    // While WS readiness frames have NOT yet been processed/acked by Hub,
    // client MUST NOT fire HTTP POST /action(play) ahead of WS readiness proof.
    expect(hub.queuedReadinessFrameCount()).toBeGreaterThanOrEqual(2);
    expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);

    // Once Hub processes/acks WS readiness, exactly 1 Play POST fires in strict order.
    hub.delayNextReadinessFrames = false;
    hub.flushDelayedReadinessFrames();
    await flushMicrotasks(24);
    await panel.updateComplete;

    const resumeIdx = hub.eventTimeline.indexOf('audio:resume_resolved');
    const actIdx = hub.eventTimeline.indexOf('ws:activity.update(audio_ready=true)');
    const readyIdx = hub.eventTimeline.indexOf('ws:app.readiness(audio_ready=true)');
    const hubIdx = hub.eventTimeline.indexOf('hub:readiness_processed');
    const postIdx = hub.eventTimeline.indexOf('http:post_play(upd-suspended-ordered)');
    expect(resumeIdx).toBeGreaterThanOrEqual(0);
    expect(actIdx).toBeGreaterThan(resumeIdx);
    expect(readyIdx).toBeGreaterThan(actIdx);
    expect(hubIdx).toBeGreaterThan(readyIdx);
    expect(postIdx).toBeGreaterThan(hubIdx);
    expect(hub.refusedReasons).toEqual([]);
    expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(1);
    expect(audioEngine.micAcquireCalls).toBe(0);
    expect(statusBadgeText(panel, 'upd-suspended-ordered')).toBe('Played');
  });

  it('CTRL-1: suspended output fail-closed refusal does not advance card state falsely and keeps AudioContext replacement separate', async () => {
    const { hub, audioEngine, panel } = await mountHarness([
      makeUpdate({ id: 'upd-suspended-fail', delivery_status: 'catch_up' }),
    ]);

    audioEngine.triggerOutputInterruption();
    const resumeDeferred = createDeferred<boolean>();
    audioEngine.resumeImpl = () => resumeDeferred.promise;
    const framesBefore = hub.receivedWireFrames.length;

    playButton(panel, 'upd-suspended-fail')!.click();
    await flushMicrotasks(8);

    // Output fails to resume (remains suspended).
    audioEngine.outputRunning = false;
    resumeDeferred.resolve(false);
    await flushMicrotasks(16);
    await panel.updateComplete;

    expect(
      hub.receivedWireFrames.slice(framesBefore).filter((f) => f.audio_ready === true)
    ).toHaveLength(0);
    expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);
    expect(audioEngine.renderedFrameCount).toBe(0);
    expect(playNoticeText(panel, 'upd-suspended-fail')).toBe(AUDIO_UNLOCK_FAILED_TEXT);
    expect(statusBadgeText(panel, 'upd-suspended-fail')).toBe('Catch-up');

    // Separate boundary check: zombie suspended AudioContext is NOT recreated here.
    const origAudioContext = globalThis.AudioContext;
    let creations = 0;
    class ZombieAudioContext {
      state: AudioContextState = 'suspended';
      onstatechange: (() => void) | null = null;
      constructor() {
        creations++;
      }
      resume(): Promise<void> {
        return Promise.resolve();
      }
      close(): Promise<void> {
        this.state = 'closed';
        return Promise.resolve();
      }
    }
    (globalThis as unknown as { AudioContext: typeof ZombieAudioContext }).AudioContext =
      ZombieAudioContext;
    try {
      const engine = new BrowserVoiceAudioEngine();
      expect(await engine.resumePlaybackOutput()).toBe(false);
      expect(await engine.resumePlaybackOutput()).toBe(false);
      expect(creations).toBe(1);
    } finally {
      (globalThis as unknown as { AudioContext: typeof AudioContext }).AudioContext =
        origAudioContext;
    }
  });

  it('CTRL-2: stale lease (lost to another device or generation drift mid-resume) fails closed with zero Play POSTs, zero unauthorized audio, and zero passive takeover', async () => {
    // (a) Lease lost mid-resume to another active device
    {
      const { hub, audioEngine, panel } = await mountHarness([
        makeUpdate({ id: 'upd-lease-lost' }),
      ]);
      audioEngine.triggerOutputInterruption();
      const resumeDeferred = createDeferred<boolean>();
      audioEngine.resumeImpl = () => resumeDeferred.promise;
      const framesBefore = hub.receivedWireFrames.length;

      playButton(panel, 'upd-lease-lost')!.click();
      await flushMicrotasks(6);

      hub.leaseOwner = false;
      hub.leaseGeneration = 2;
      hub.socket!.receiveJson({
        v: 1,
        type: 'playback.lease',
        epoch: hub.epoch,
        owner: false,
        generation: 2,
        reason: 'claimed_elsewhere',
      });
      await flushMicrotasks(6);

      audioEngine.outputRunning = true;
      resumeDeferred.resolve(true);
      await flushMicrotasks(16);
      await panel.updateComplete;

      const sentAfter = hub.receivedWireFrames.slice(framesBefore);
      expect(sentAfter.filter((f) => f.audio_ready === true)).toHaveLength(0);
      expect(sentAfter.filter((f) => f.type === 'playback.claim')).toHaveLength(0);
      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);
      expect(audioEngine.renderedFrameCount).toBe(0);
      expect(playNoticeText(panel, 'upd-lease-lost')).toContain('Select Listen here');
      panel.remove();
    }

    // (b) Lease generation drifted mid-resume while still owner (stale lease generation)
    {
      const { hub, audioEngine, panel } = await mountHarness([
        makeUpdate({ id: 'upd-lease-drift' }),
      ]);
      audioEngine.triggerOutputInterruption();
      const resumeDeferred = createDeferred<boolean>();
      audioEngine.resumeImpl = () => resumeDeferred.promise;
      const framesBefore = hub.receivedWireFrames.length;

      playButton(panel, 'upd-lease-drift')!.click();
      await flushMicrotasks(6);

      hub.leaseGeneration = 2;
      hub.socket!.receiveJson({
        v: 1,
        type: 'playback.lease',
        epoch: hub.epoch,
        owner: true,
        generation: 2,
        reason: 'reclaimed',
      });
      await flushMicrotasks(6);

      audioEngine.outputRunning = true;
      resumeDeferred.resolve(true);
      await flushMicrotasks(16);
      await panel.updateComplete;

      expect(
        hub.receivedWireFrames.slice(framesBefore).filter((f) => f.audio_ready === true)
      ).toHaveLength(0);
      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);
      expect(audioEngine.renderedFrameCount).toBe(0);
      expect(playNoticeText(panel, 'upd-lease-drift')).toContain('Select Play to try again');
      panel.remove();
    }
  });

  it('CTRL-3: hidden tab fails closed both before tap and when hidden mid-resume (zero positive readiness, zero Play POSTs, zero unauthorized audio)', async () => {
    // (a) Hidden before Play tap
    {
      const { hub, audioEngine, panel } = await mountHarness([
        makeUpdate({ id: 'upd-hidden-before' }),
      ]);
      audioEngine.triggerOutputInterruption();
      setVisibility('hidden');
      const framesBefore = hub.receivedWireFrames.length;

      playButton(panel, 'upd-hidden-before')!.click();
      await flushMicrotasks(16);
      await panel.updateComplete;

      expect(
        hub.receivedWireFrames.slice(framesBefore).filter((f) => f.audio_ready === true)
      ).toHaveLength(0);
      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);
      expect(audioEngine.renderedFrameCount).toBe(0);
      setVisibility('visible');
      panel.remove();
    }

    // (b) Transitions to hidden while deferred resume is pending
    {
      const { hub, audioEngine, panel } = await mountHarness([
        makeUpdate({ id: 'upd-hidden-mid' }),
      ]);
      audioEngine.triggerOutputInterruption();
      const resumeDeferred = createDeferred<boolean>();
      audioEngine.resumeImpl = () => resumeDeferred.promise;
      const framesBefore = hub.receivedWireFrames.length;

      playButton(panel, 'upd-hidden-mid')!.click();
      await flushMicrotasks(6);

      setVisibility('hidden');
      audioEngine.outputRunning = true;
      resumeDeferred.resolve(true);
      await flushMicrotasks(16);
      await panel.updateComplete;

      expect(
        hub.receivedWireFrames.slice(framesBefore).filter((f) => f.audio_ready === true)
      ).toHaveLength(0);
      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);
      expect(audioEngine.renderedFrameCount).toBe(0);
      expect(playNoticeText(panel, 'upd-hidden-mid')).toContain(
        'Keep this tab open and audio ready'
      );
      setVisibility('visible');
      panel.remove();
    }
  });

  it('CTRL-4: muted device fails closed both before tap and when muted mid-resume (zero Play POSTs, zero unauthorized audio)', async () => {
    // (a) Muted before Play tap
    {
      const { hub, audioEngine, store, panel } = await mountHarness([
        makeUpdate({ id: 'upd-muted-before' }),
      ]);
      audioEngine.triggerOutputInterruption();
      hub.device = { ...hub.device, muted: true, revision: 2 };
      await store.hydrateDevicePermission();
      await flushMicrotasks(8);
      await panel.updateComplete;
      const framesBefore = hub.receivedWireFrames.length;

      playButton(panel, 'upd-muted-before')!.click();
      await flushMicrotasks(12);
      await panel.updateComplete;

      expect(audioEngine.resumeCalls).toBe(0);
      expect(
        hub.receivedWireFrames.slice(framesBefore).filter((f) => f.audio_ready === true)
      ).toHaveLength(0);
      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);
      expect(audioEngine.renderedFrameCount).toBe(0);
      expect(playNoticeText(panel, 'upd-muted-before')).toBe(
        'Muted on this device. Unmute to play.'
      );
      panel.remove();
    }

    // (b) Muted mid-resume while deferred resume is pending
    {
      const { hub, audioEngine, store, panel } = await mountHarness([
        makeUpdate({ id: 'upd-muted-mid' }),
      ]);
      audioEngine.triggerOutputInterruption();
      const resumeDeferred = createDeferred<boolean>();
      audioEngine.resumeImpl = () => resumeDeferred.promise;
      const framesBefore = hub.receivedWireFrames.length;

      playButton(panel, 'upd-muted-mid')!.click();
      await flushMicrotasks(6);

      hub.device = { ...hub.device, muted: true, revision: 2 };
      await store.hydrateDevicePermission();
      await flushMicrotasks(6);

      audioEngine.outputRunning = true;
      resumeDeferred.resolve(true);
      await flushMicrotasks(16);
      await panel.updateComplete;

      expect(
        hub.receivedWireFrames.slice(framesBefore).filter((f) => f.audio_ready === true)
      ).toHaveLength(0);
      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);
      expect(audioEngine.renderedFrameCount).toBe(0);
      expect(playNoticeText(panel, 'upd-muted-mid')).toBe('Muted on this device. Unmute to play.');
      panel.remove();
    }
  });

  it('CTRL-5: access revocation (WS 4401) fails closed both before tap and mid-resume (zero Play POSTs, zero unauthorized audio)', async () => {
    // (a) 4401 revocation before Play tap
    {
      const { hub, audioEngine, panel } = await mountHarness([
        makeUpdate({ id: 'upd-4401-before' }),
      ]);
      const framesBefore = hub.receivedWireFrames.length;
      hub.socket!.close(4401, 'unauthorized');
      await flushMicrotasks(8);
      await panel.updateComplete;

      playButton(panel, 'upd-4401-before')!.click();
      await flushMicrotasks(12);
      await panel.updateComplete;

      expect(audioEngine.resumeCalls).toBe(0);
      expect(
        hub.receivedWireFrames.slice(framesBefore).filter((f) => f.audio_ready === true)
      ).toHaveLength(0);
      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);
      expect(audioEngine.renderedFrameCount).toBe(0);
      expect(playNoticeText(panel, 'upd-4401-before')).toBe(RECONNECT_PREFLIGHT_COPY);
      panel.remove();
    }

    // (b) 4401 revocation mid-resume while deferred resume is pending
    {
      const { hub, audioEngine, panel } = await mountHarness([makeUpdate({ id: 'upd-4401-mid' })]);
      audioEngine.triggerOutputInterruption();
      const resumeDeferred = createDeferred<boolean>();
      audioEngine.resumeImpl = () => resumeDeferred.promise;
      const framesBefore = hub.receivedWireFrames.length;

      playButton(panel, 'upd-4401-mid')!.click();
      await flushMicrotasks(6);

      hub.socket!.close(4401, 'unauthorized');
      await flushMicrotasks(6);

      audioEngine.outputRunning = true;
      resumeDeferred.resolve(true);
      await flushMicrotasks(16);
      await panel.updateComplete;

      expect(
        hub.receivedWireFrames.slice(framesBefore).filter((f) => f.audio_ready === true)
      ).toHaveLength(0);
      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);
      expect(audioEngine.renderedFrameCount).toBe(0);
      expect(playNoticeText(panel, 'upd-4401-mid')).toBe(RECONNECT_PREFLIGHT_COPY);
      panel.remove();
    }
  });

  it('CTRL-6: zero duplicate Play on rapid double-click (fresh readiness) and 409 conflict refresh without blind automatic replay', async () => {
    // (a) Rapid double-click with fresh running readiness -> exactly 1 Play POST
    {
      const { hub, panel } = await mountHarness([makeUpdate({ id: 'upd-dedupe' })]);
      playButton(panel, 'upd-dedupe')!.click();
      playButton(panel, 'upd-dedupe')!.click();
      await flushMicrotasks(24);
      await panel.updateComplete;

      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(1);
      expect(statusBadgeText(panel, 'upd-dedupe')).toBe('Played');
      panel.remove();
    }

    // (b) 409 revision_conflict -> GET refresh, 0 blind replay, explicit retry succeeds
    {
      const { hub, panel } = await mountHarness([
        makeUpdate({ id: 'upd-409', revision: 1, delivery_status: 'pending' }),
      ]);
      const listBefore = hub.listGetCount;
      hub.updates[0] = {
        ...hub.updates[0],
        delivery_status: 'catch_up',
        revision: 2,
        cursor_seq: ++hub.cursorSeq,
      };

      playButton(panel, 'upd-409')!.click();
      await flushMicrotasks(20);
      await panel.updateComplete;

      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(1);
      expect(hub.actionPostRequests[0].body.expected_revision).toBe(1);
      expect(hub.listGetCount).toBeGreaterThan(listBefore);
      expect(panel.renderRoot.textContent).toContain('Update state changed:');

      playButton(panel, 'upd-409')!.click();
      await flushMicrotasks(24);
      await panel.updateComplete;

      const plays = hub.actionPostRequests.filter((r) => r.body.action === 'play');
      expect(plays).toHaveLength(2);
      expect(plays[1].body.expected_revision).toBe(2);
      expect(statusBadgeText(panel, 'upd-409')).toBe('Played');
      panel.remove();
    }
  });

  it('CTRL-7: Stop during readiness/play, Reconnect during readiness/play, and stale epoch/seq readiness ACKs all fail closed', async () => {
    // (a) Stop during pending readiness barrier: 0 Play POSTs, 0 post-Stop frames.
    {
      const { hub, audioEngine, controller, panel } = await mountHarness([
        makeUpdate({ id: 'upd-stop-readiness' }),
      ]);
      hub.delayNextReadinessFrames = true;
      playButton(panel, 'upd-stop-readiness')!.click();
      await flushMicrotasks(12);
      expect(hub.queuedReadinessFrameCount()).toBeGreaterThanOrEqual(1);
      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);

      // User presses Stop while readiness ACK is still in flight.
      controller.stopPlayback();
      await flushMicrotasks(12);

      // Late ACK arriving after Stop must NOT trigger Play or render audio.
      hub.delayNextReadinessFrames = false;
      hub.flushDelayedReadinessFrames();
      await flushMicrotasks(20);
      await panel.updateComplete;

      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);
      expect(audioEngine.renderedFrameCount).toBe(0);
      expect(statusBadgeText(panel, 'upd-stop-readiness')).toBe('Catch-up');
      panel.remove();
    }

    // (b) Reconnect (epoch 1 -> 2) during pending readiness barrier: fails closed, 0 Play POSTs.
    {
      const { hub, audioEngine, controller, panel } = await mountHarness([
        makeUpdate({ id: 'upd-reconnect-readiness' }),
      ]);
      hub.delayNextReadinessFrames = true;
      playButton(panel, 'upd-reconnect-readiness')!.click();
      await flushMicrotasks(12);
      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);

      // Transport drops and reconnects at epoch 2 before epoch-1 readiness ACK arrives.
      hub.socket!.close(1006, 'network_drop');
      await flushMicrotasks(8);
      hub.epoch = 2;
      hub.delayNextReadinessFrames = false;
      await controller.connect({ claimPlayback: true });
      await flushMicrotasks(20);
      await panel.updateComplete;

      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);
      expect(audioEngine.renderedFrameCount).toBe(0);
      panel.remove();
    }

    // (c) Stale readiness ACKs (earlier epoch or wrong seq) must NOT satisfy current Play.
    {
      const { hub, panel } = await mountHarness([makeUpdate({ id: 'upd-stale-ack' })]);
      hub.delayNextReadinessFrames = true;
      const framesBefore = hub.receivedWireFrames.length;

      playButton(panel, 'upd-stale-ack')!.click();
      await flushMicrotasks(12);

      const sentReadiness = hub.receivedWireFrames
        .slice(framesBefore)
        .find((f) => f.type === 'app.readiness' && typeof f.seq === 'number');
      expect(sentReadiness).toBeDefined();
      const liveSeq = Number(sentReadiness!.seq);

      // Inject stale-epoch ACK and wrong-seq ACK; neither may unblock HTTP Play.
      hub.socket!.receiveJson({
        v: 1,
        type: 'app.readiness.ack',
        epoch: hub.epoch + 99,
        seq: liveSeq,
        ready: true,
      });
      hub.socket!.receiveJson({
        v: 1,
        type: 'app.readiness.ack',
        epoch: hub.epoch,
        seq: liveSeq + 99,
        ready: true,
      });
      await flushMicrotasks(16);
      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);

      // Flushing the real delayed frame emits the matching (epoch, liveSeq) ACK -> 1 Play POST.
      hub.delayNextReadinessFrames = false;
      hub.flushDelayedReadinessFrames();
      await flushMicrotasks(24);
      await panel.updateComplete;

      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(1);
      expect(statusBadgeText(panel, 'upd-stale-ack')).toBe('Played');
      panel.remove();
    }
  });

  it('CTRL-8: mixed-version matrix (new Web / old Hub, failed negotiated barrier never downgrades, and reconnect losing app_readiness_ack_v1)', async () => {
    // (a) New Web / Old Hub (app_readiness_v1 without app_readiness_ack_v1):
    // must NEVER send seq (which would close old Hub WS with 1002) and preserves legacy Play.
    {
      const { hub, audioEngine, controller, panel } = await mountHarness(
        [makeUpdate({ id: 'upd-old-hub' })],
        { grantAppReadinessAckCapability: false }
      );
      expect(controller.getState().connectionState).toBe('connected');

      // Test both suspended recovery and running Play on old Hub.
      audioEngine.triggerOutputInterruption();
      const framesBefore = hub.receivedWireFrames.length;
      playButton(panel, 'upd-old-hub')!.click();
      await flushMicrotasks(24);
      await panel.updateComplete;

      const sentReadiness = hub.receivedWireFrames
        .slice(framesBefore)
        .filter((f) => f.type === 'app.readiness');
      expect(sentReadiness.length).toBeGreaterThanOrEqual(1);
      expect(sentReadiness.every((f) => f.seq === undefined)).toBe(true);
      expect(controller.getState().connectionState).toBe('connected');
      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(1);
      expect(statusBadgeText(panel, 'upd-old-hub')).toBe('Played');
      panel.remove();
    }

    // (b) Both New + negotiated barrier fails (ready: false): NEVER downgrades to unsequenced Play.
    {
      const { hub, audioEngine, panel } = await mountHarness([
        makeUpdate({ id: 'upd-no-downgrade', delivery_status: 'catch_up' }),
      ]);
      hub.forceReadinessAckReady = false;
      const framesBefore = hub.receivedWireFrames.length;

      playButton(panel, 'upd-no-downgrade')!.click();
      await flushMicrotasks(24);
      await panel.updateComplete;

      const sentReadiness = hub.receivedWireFrames
        .slice(framesBefore)
        .filter((f) => f.type === 'app.readiness');
      expect(sentReadiness).toHaveLength(1);
      expect(typeof sentReadiness[0].seq).toBe('number');
      expect(hub.actionPostRequests.filter((r) => r.body.action === 'play')).toHaveLength(0);
      expect(audioEngine.renderedFrameCount).toBe(0);
      expect(playNoticeText(panel, 'upd-no-downgrade')).toBe(AUDIO_UNLOCK_FAILED_TEXT);
      expect(statusBadgeText(panel, 'upd-no-downgrade')).toBe('Catch-up');
      panel.remove();
    }

    // (c) Reconnect losing app_readiness_ack_v1 grant: epoch 1 uses seq, epoch 2 omits seq and stays connected.
    {
      const { hub, controller, panel } = await mountHarness([
        makeUpdate({ id: 'upd-reconn-1' }),
        makeUpdate({ id: 'upd-reconn-2', cursor_seq: 11 }),
      ]);

      // Epoch 1: app_readiness_ack_v1 granted -> sequenced readiness barrier.
      const framesBefore1 = hub.receivedWireFrames.length;
      playButton(panel, 'upd-reconn-1')!.click();
      await flushMicrotasks(24);
      await panel.updateComplete;
      expect(
        hub.receivedWireFrames
          .slice(framesBefore1)
          .some((f) => f.type === 'app.readiness' && typeof f.seq === 'number')
      ).toBe(true);
      expect(statusBadgeText(panel, 'upd-reconn-1')).toBe('Played');

      // Reconnect to epoch 2 without app_readiness_ack_v1 (e.g. rolling deploy / old Hub).
      hub.socket!.close(1006, 'network_drop');
      await flushMicrotasks(8);
      hub.epoch = 2;
      hub.grantAppReadinessAckCapability = false;
      await controller.connect({ claimPlayback: true });
      await flushMicrotasks(16);

      const framesBefore2 = hub.receivedWireFrames.length;
      playButton(panel, 'upd-reconn-2')!.click();
      await flushMicrotasks(24);
      await panel.updateComplete;

      const sent2 = hub.receivedWireFrames
        .slice(framesBefore2)
        .filter((f) => f.type === 'app.readiness');
      expect(sent2.every((f) => f.seq === undefined)).toBe(true);
      expect(controller.getState().connectionState).toBe('connected');
      expect(statusBadgeText(panel, 'upd-reconn-2')).toBe('Played');
      panel.remove();
    }
  });
});
