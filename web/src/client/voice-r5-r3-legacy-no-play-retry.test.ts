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
 * Red->Green R3 proofs WITHOUT play_retry_v1 negotiated:
 * 1. Same-ID unlabelled automatic reply when cardPlayStates[msgId] has
 *    { phase: 'playing', attemptId: null } from earlier automatic playback
 *    MUST be cancelled when muted at start (no null/null bypass).
 * 2. Same-ID unlabelled automatic reply without play_retry_v1 starting unmuted
 *    (leaving { phase: 'playing', attemptId: null }) and muted mid-flight MUST
 *    interrupt with device_muted and 0 completed credit.
 * 3. Without play_retry_v1, genuine Hub-signalled manual Play and foreground
 *    recap (user_initiated: true) are preserved while muted (both at start and
 *    across mid-flight mute), whereas legacy unlabelled replies fail closed.
 */

import { describe, it, expect, beforeEach, afterEach } from 'vitest';
import { VoiceController } from './voice-controller.js';
import type { VoiceAudioEngine } from './voice-audio.js';
import {
  FrameFlags,
  FrameKind,
  VOICE_PROTOCOL_VERSION,
  VOICE_WS_EXT_SUBPROTOCOL,
  defaultAudioFormat,
  encodeAudioFrame,
  type AudioFormat,
} from './voice-protocol.js';
import { getVoiceProactiveStore, resetVoiceProactiveStoreForTests } from './voice-proactive.js';
import { resetVoiceEventsStateForTests } from './voice-events.js';

interface EnqueuedFrame {
  generation: number;
  seq: number;
  bytes: number;
}

class R5R3AudioEngine {
  flushedMinGenerations: number[] = [];
  enqueuedFrames: EnqueuedFrame[] = [];
  private renderedCallbacks = new Map<
    string,
    (
      generation: number,
      seq: number,
      queueDepth: number,
      metrics?: { pcmBytes: number; nonzeroSamples: number }
    ) => void
  >();

  isOutputRunning(): boolean {
    return true;
  }
  acquireMicrophone(): Promise<MediaStream> {
    return Promise.resolve({
      getTracks: () => [],
      getAudioTracks: () => [],
    } as unknown as MediaStream);
  }
  stopMediaStream(): void {}
  startCaptureWorklet(): Promise<{ stop: () => void }> {
    return Promise.resolve({ stop: () => {} });
  }
  enqueuePlaybackFrame(
    generation: number,
    seq: number,
    pcm: Uint8Array,
    _format: AudioFormat,
    onRendered?: (
      generation: number,
      seq: number,
      queueDepth: number,
      metrics?: { pcmBytes: number; nonzeroSamples: number }
    ) => void
  ): Promise<void> {
    this.enqueuedFrames.push({ generation, seq, bytes: pcm.byteLength });
    if (onRendered) {
      this.renderedCallbacks.set(`${generation}:${seq}`, onRendered);
    }
    return Promise.resolve();
  }
  renderFrame(generation: number, seq: number, queueDepth = 0): void {
    const cb = this.renderedCallbacks.get(`${generation}:${seq}`);
    if (!cb) {
      throw new Error(`No rendered callback registered for gen=${generation} seq=${seq}`);
    }
    cb(generation, seq, queueDepth, { pcmBytes: 960, nonzeroSamples: 120 });
  }
  setOutputInterruptionListener(): void {}
  setUnderrunListener(): void {}
  setGapListener(): void {}
  setQueueDropListener(): void {}
  unlockPlayback(): void {}
  flushPlayback(minGeneration: number): void {
    this.flushedMinGenerations.push(minGeneration);
  }
  dispose(): void {}
}

class R5R3Socket {
  static OPEN = 1;
  static CLOSED = 3;
  readonly url: string;
  readonly protocols: string[];
  protocol: string;
  readyState = 0;
  binaryType = 'arraybuffer';
  sent: Array<string | ArrayBuffer> = [];
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;

  constructor(url: string, protocols: string[], negotiatedProtocol: string) {
    this.url = url;
    this.protocols = protocols;
    this.protocol = negotiatedProtocol;
  }

  send(data: string | ArrayBuffer): void {
    this.sent.push(data);
  }

  close(code = 1000, reason = ''): void {
    if (this.readyState === 3) return;
    this.readyState = 3;
    this.onclose?.({ code, reason, wasClean: code === 1000 } as CloseEvent);
  }

  open(): void {
    this.readyState = 1;
    this.onopen?.(new Event('open'));
  }

  receiveControl(obj: Record<string, unknown>): void {
    this.onmessage?.({
      data: JSON.stringify({ v: VOICE_PROTOCOL_VERSION, ...obj }),
    } as MessageEvent);
  }

  receivePlaybackFrame(epoch: number, generation: number, seq: number): void {
    const payload = new Uint8Array(960);
    payload.fill(0x42);
    const frame = encodeAudioFrame({
      version: VOICE_PROTOCOL_VERSION,
      kind: FrameKind.Playback,
      flags: FrameFlags.None,
      streamId: 1,
      epoch,
      generation,
      sequence: seq,
      payload,
    });
    this.onmessage?.({ data: frame } as MessageEvent);
  }

  sentControls(): Array<Record<string, unknown>> {
    return this.sent
      .filter((s): s is string => typeof s === 'string')
      .map((s) => JSON.parse(s) as Record<string, unknown>);
  }
}

function setMuted(muted: boolean): void {
  const store = getVoiceProactiveStore();
  store.applyDevicePermissionFromServer(
    {
      owner_user_id: 'u-r5-r3',
      installation_id: store.getState().installationId,
      device_label: 'Synthetic R5-R3 Legacy Browser',
      allow_announcements: true,
      muted,
      revision: store.getState().deviceRevision + 1,
    },
    false
  );
}

/**
 * Connects WITHOUT play_retry_v1 negotiated so wsClient.playRetryNegotiated === false.
 */
async function connectWithoutPlayRetry(): Promise<{
  controller: VoiceController;
  socket: R5R3Socket;
  audio: R5R3AudioEngine;
}> {
  const audio = new R5R3AudioEngine();
  let socket!: R5R3Socket;
  const controller = new VoiceController({
    audioEngine: audio as unknown as VoiceAudioEngine,
    wsOptions: {
      url: 'ws://localhost:8080/api/v1/voice/ws',
      wsFactory: (url, protocols) => {
        socket = new R5R3Socket(
          url,
          Array.isArray(protocols) ? protocols : protocols ? [protocols] : [],
          VOICE_WS_EXT_SUBPROTOCOL
        );
        return socket as unknown as WebSocket;
      },
    },
  });

  const connectPromise = controller.connect();
  socket.open();
  socket.receiveControl({
    type: 'session.ready',
    session_id: 'vs_r5_r3_legacy',
    epoch: 1,
    audio: defaultAudioFormat(),
    credit_window_frames: 12,
    idle_timeout_ms: 60000,
    pending_count: 0,
    reconciled: true,
    // Intentionally omits play_retry_v1!
    capabilities: [
      'continuity',
      'proactive',
      'proactive_catchup_recap_v1',
      'catchup_recap_v1',
      'app_readiness_v1',
    ],
    playback_owner: true,
    lease_generation: 1,
  });
  await connectPromise;
  socket.sent = [];
  return { controller, socket, audio };
}

describe('R5 R3 browser mute defense without play_retry_v1 (no null/null bypass)', () => {
  beforeEach(() => {
    resetVoiceProactiveStoreForTests();
    resetVoiceEventsStateForTests();
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      value: 'visible',
    });
  });

  afterEach(() => {
    resetVoiceProactiveStoreForTests();
    resetVoiceEventsStateForTests();
  });

  it('cancels same-ID automatic reply at start when earlier automatic playback set playing/null (no play_retry_v1)', async () => {
    const { controller, socket, audio } = await connectWithoutPlayRetry();
    setMuted(false);

    // 1. Earlier automatic reply playback starts unmuted and receives its first frame,
    //    which sets cardPlayStates['msg_auto_1'] = { phase: 'playing', attemptId: null }.
    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_auto_first',
      stream_id: 1,
      generation: 1,
      kind: 'reply',
      audio: defaultAudioFormat(),
      start_seq: 0,
      message_ids: ['msg_auto_1'],
    });
    socket.receivePlaybackFrame(1, 1, 0);
    await Promise.resolve();
    expect(controller.getState().cardPlayStates['msg_auto_1']?.phase).toBe('playing');
    expect(controller.getState().cardPlayStates['msg_auto_1']?.attemptId).toBeNull();

    // 2. Mute device, then a same-ID unlabelled automatic replay arrives at start.
    setMuted(true);
    socket.sent = [];
    audio.enqueuedFrames = [];

    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_auto_replay_muted',
      stream_id: 2,
      generation: 2,
      kind: 'reply',
      audio: defaultAudioFormat(),
      start_seq: 0,
      message_ids: ['msg_auto_1'],
    });
    socket.receivePlaybackFrame(1, 2, 0);

    // MUST cancel with device_muted and enqueue 0 frames (no null/null bypass).
    expect(audio.enqueuedFrames).toHaveLength(0);
    expect(
      socket
        .sentControls()
        .filter(
          (m) =>
            m.type === 'session.cancel' &&
            m.playback_id === 'pb_auto_replay_muted' &&
            m.reason === 'device_muted'
        )
    ).toHaveLength(1);

    controller.destroyForTests();
  });

  it('interrupts same-ID automatic reply on mid-flight mute when playing/null was set from earlier automatic audio (no play_retry_v1)', async () => {
    const { controller, socket, audio } = await connectWithoutPlayRetry();
    setMuted(false);

    // Earlier automatic playback sets cardPlayStates['msg_mid_1'] = { phase: 'playing', attemptId: null }.
    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_mid_first',
      stream_id: 1,
      generation: 10,
      kind: 'reply',
      audio: defaultAudioFormat(),
      start_seq: 0,
      message_ids: ['msg_mid_1'],
    });
    socket.receivePlaybackFrame(1, 10, 0);
    await Promise.resolve();
    expect(controller.getState().cardPlayStates['msg_mid_1']?.phase).toBe('playing');
    expect(controller.getState().cardPlayStates['msg_mid_1']?.attemptId).toBeNull();

    // Same-ID automatic replay starts unmuted while playing/null is already present, then muted mid-flight.
    socket.sent = [];
    audio.enqueuedFrames = [];
    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_mid_second',
      stream_id: 2,
      generation: 11,
      kind: 'reply',
      audio: defaultAudioFormat(),
      start_seq: 0,
      message_ids: ['msg_mid_1'],
    });
    socket.receivePlaybackFrame(1, 11, 0);
    expect(audio.enqueuedFrames).toHaveLength(1);

    setMuted(true);
    socket.receivePlaybackFrame(1, 11, 1);

    expect(audio.enqueuedFrames).toHaveLength(1);
    expect(controller.getState().playbackActive).toBe(false);
    expect(
      socket
        .sentControls()
        .filter((m) => m.type === 'session.cancel' && m.reason === 'device_muted')
    ).toHaveLength(1);
    expect(
      socket.sentControls().filter((m) => m.type === 'playback.ack' && m.status === 'completed')
    ).toHaveLength(0);

    controller.destroyForTests();
  });

  it('without play_retry_v1, preserves Hub-signalled user_initiated manual Play and foreground recap while failing closed on unlabelled legacy reply', async () => {
    const { controller, socket, audio } = await connectWithoutPlayRetry();
    setMuted(true);

    // 1. Genuine Hub-signalled manual Play (user_initiated: true, no attempt_id) -> plays & completes!
    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_sig_manual',
      stream_id: 1,
      generation: 20,
      kind: 'reply',
      user_initiated: true,
      audio: defaultAudioFormat(),
      start_seq: 0,
      message_ids: ['msg_sig_1'],
    });
    socket.receivePlaybackFrame(1, 20, 0);
    socket.receiveControl({
      type: 'playback.end',
      epoch: 1,
      playback_id: 'pb_sig_manual',
      generation: 20,
      reason: 'generated',
      last_sent_seq: 0,
    });
    audio.renderFrame(20, 0);

    // 2. Genuine Hub-signalled foreground recap (user_initiated: true) -> plays & completes!
    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_sig_recap',
      stream_id: 2,
      generation: 21,
      kind: 'catchup_recap',
      user_initiated: true,
      audio: defaultAudioFormat(),
      start_seq: 0,
      message_ids: ['msg_r1', 'msg_r2'],
    });
    socket.receivePlaybackFrame(1, 21, 0);
    socket.receiveControl({
      type: 'playback.end',
      epoch: 1,
      playback_id: 'pb_sig_recap',
      generation: 21,
      reason: 'generated',
      last_sent_seq: 0,
    });
    audio.renderFrame(21, 0);

    // 3. Unlabelled legacy reply (no attempt_id, no user_initiated) -> fails closed when muted!
    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_legacy_unlabelled',
      stream_id: 3,
      generation: 22,
      kind: 'reply',
      audio: defaultAudioFormat(),
      start_seq: 0,
      message_ids: ['msg_sig_1'],
    });
    socket.receivePlaybackFrame(1, 22, 0);

    expect(audio.enqueuedFrames.map((f) => f.generation)).toEqual([20, 21]);
    const completed = socket
      .sentControls()
      .filter((m) => m.type === 'playback.ack' && m.status === 'completed');
    expect(completed.map((m) => m.playback_id)).toEqual(['pb_sig_manual', 'pb_sig_recap']);
    const cancels = socket
      .sentControls()
      .filter((m) => m.type === 'session.cancel' && m.reason === 'device_muted');
    expect(cancels.map((c) => c.playback_id)).toEqual(['pb_legacy_unlabelled']);

    controller.destroyForTests();
  });
});
