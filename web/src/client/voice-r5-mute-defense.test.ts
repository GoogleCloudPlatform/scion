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
 * Offline synthetic proofs for browser-side R5 mute defense:
 * - Automatic reply, catchup_recap, and proactive_* streams are cancelled when
 *   muted (0 audio frames enqueued, 0 completed credit, session.cancel(device_muted)).
 * - Mid-flight mute fences active automatic reply and catchup_recap playback
 *   with 0 completed credit.
 * - Eligible positive controls (muted=false) play and complete normally.
 * - Intentional manual reply playback and foreground dialogue (receipt,
 *   clarification) remain playable even when muted.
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

class R5AudioEngine {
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

class R5Socket {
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

function setMuted(muted: boolean, allowAnnouncements = true): void {
  const store = getVoiceProactiveStore();
  store.applyDevicePermissionFromServer(
    {
      owner_user_id: 'u-r5-synth',
      installation_id: store.getState().installationId,
      device_label: 'Synthetic R5 Browser',
      allow_announcements: allowAnnouncements,
      muted,
      revision: store.getState().deviceRevision + 1,
    },
    false
  );
}

async function connectR5(): Promise<{
  controller: VoiceController;
  socket: R5Socket;
  audio: R5AudioEngine;
}> {
  const audio = new R5AudioEngine();
  let socket!: R5Socket;
  const controller = new VoiceController({
    audioEngine: audio as unknown as VoiceAudioEngine,
    wsOptions: {
      url: 'ws://localhost:8080/api/v1/voice/ws',
      wsFactory: (url, protocols) => {
        socket = new R5Socket(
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
    session_id: 'vs_r5_web',
    epoch: 1,
    audio: defaultAudioFormat(),
    credit_window_frames: 12,
    idle_timeout_ms: 60000,
    pending_count: 0,
    reconciled: true,
    capabilities: [
      'continuity',
      'proactive',
      'proactive_catchup_recap_v1',
      'catchup_recap_v1',
      'play_retry_v1',
      'app_readiness_v1',
    ],
    playback_owner: true,
    lease_generation: 1,
  });
  await connectPromise;
  socket.sent = [];
  return { controller, socket, audio };
}

describe('R5 browser mute defense for automatic reply and catchup_recap', () => {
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

  it('cancels automatic reply, catchup_recap, and proactive_* when muted with 0 frames enqueued and 0 completed credit', async () => {
    const { controller, socket, audio } = await connectR5();
    setMuted(true, false);

    const cases = [
      { kind: 'proactive_update', pbId: 'pb_pu_1', gen: 1, msgIds: ['upd-1'] },
      { kind: 'proactive_digest', pbId: 'pb_pd_2', gen: 2, msgIds: ['dig-1'] },
      { kind: 'proactive_catchup_recap', pbId: 'pb_pcr_3', gen: 3, msgIds: ['pcr-1'] },
      { kind: 'reply', pbId: 'pb_reply_4', gen: 4, msgIds: ['msg-reply-1'] },
      { kind: 'catchup_recap', pbId: 'pb_recap_5', gen: 5, msgIds: ['msg-recap-1', 'msg-recap-2'] },
    ];

    for (const c of cases) {
      socket.receiveControl({
        type: 'playback.start',
        epoch: 1,
        playback_id: c.pbId,
        stream_id: c.gen,
        generation: c.gen,
        kind: c.kind,
        audio: defaultAudioFormat(),
        start_seq: 0,
        message_ids: c.msgIds,
      });
      socket.receivePlaybackFrame(1, c.gen, 0);
      socket.receivePlaybackFrame(1, c.gen, 1);
    }

    const cancels = socket
      .sentControls()
      .filter((m) => m.type === 'session.cancel' && m.reason === 'device_muted');
    expect(cancels).toHaveLength(5);
    expect(cancels.map((c) => c.playback_id)).toEqual([
      'pb_pu_1',
      'pb_pd_2',
      'pb_pcr_3',
      'pb_reply_4',
      'pb_recap_5',
    ]);
    expect(audio.enqueuedFrames).toHaveLength(0);
    expect(
      socket.sentControls().filter((m) => m.type === 'playback.ack' && m.status === 'completed')
    ).toHaveLength(0);

    controller.destroyForTests();
  });

  it('allows eligible positive controls (unmuted) for automatic reply and catchup_recap', async () => {
    const { controller, socket, audio } = await connectR5();
    setMuted(false, true);

    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_reply_ok',
      stream_id: 1,
      generation: 10,
      kind: 'reply',
      audio: defaultAudioFormat(),
      start_seq: 0,
      message_ids: ['msg-ok-1'],
    });
    socket.receivePlaybackFrame(1, 10, 0);
    socket.receiveControl({
      type: 'playback.end',
      epoch: 1,
      playback_id: 'pb_reply_ok',
      generation: 10,
      reason: 'generated',
      last_sent_seq: 0,
    });
    expect(audio.enqueuedFrames).toHaveLength(1);
    audio.renderFrame(10, 0);

    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_recap_ok',
      stream_id: 2,
      generation: 11,
      kind: 'catchup_recap',
      audio: defaultAudioFormat(),
      start_seq: 0,
      message_ids: ['msg-ok-2', 'msg-ok-3'],
    });
    socket.receivePlaybackFrame(1, 11, 0);
    socket.receiveControl({
      type: 'playback.end',
      epoch: 1,
      playback_id: 'pb_recap_ok',
      generation: 11,
      reason: 'generated',
      last_sent_seq: 0,
    });
    expect(audio.enqueuedFrames).toHaveLength(2);
    audio.renderFrame(11, 0);

    const completed = socket
      .sentControls()
      .filter((m) => m.type === 'playback.ack' && m.status === 'completed');
    expect(completed.map((m) => m.playback_id)).toEqual(['pb_reply_ok', 'pb_recap_ok']);
    expect(socket.sentControls().filter((m) => m.type === 'session.cancel')).toHaveLength(0);

    controller.destroyForTests();
  });

  it('fences mid-flight mute during active automatic reply and catchup_recap with zero completed credit', async () => {
    for (const kind of ['reply', 'catchup_recap'] as const) {
      const { controller, socket, audio } = await connectR5();
      setMuted(false, true);

      socket.receiveControl({
        type: 'playback.start',
        epoch: 1,
        playback_id: `pb_mid_${kind}`,
        stream_id: 1,
        generation: 20,
        kind,
        audio: defaultAudioFormat(),
        start_seq: 0,
        message_ids: kind === 'reply' ? ['msg-mid-1'] : ['msg-mid-1', 'msg-mid-2'],
      });
      socket.receivePlaybackFrame(1, 20, 0);
      expect(audio.enqueuedFrames).toHaveLength(1);
      expect(controller.getState().playbackActive).toBe(true);

      // Flip device muted mid-playback before remaining frames arrive.
      setMuted(true, true);
      socket.receivePlaybackFrame(1, 20, 1);
      socket.receivePlaybackFrame(1, 20, 2);

      // Trailing frames dropped, output flushed, session.cancel(device_muted) sent, zero completed credit.
      expect(audio.enqueuedFrames).toHaveLength(1);
      expect(controller.getState().playbackActive).toBe(false);
      const cancels = socket
        .sentControls()
        .filter((m) => m.type === 'session.cancel' && m.reason === 'device_muted');
      expect(cancels).toHaveLength(1);
      expect(
        socket.sentControls().filter((m) => m.type === 'playback.ack' && m.status === 'completed')
      ).toHaveLength(0);

      controller.destroyForTests();
    }
  });

  it('preserves intentional manual reply playback and foreground dialogue (receipt, clarification) when muted', async () => {
    const { controller, socket, audio } = await connectR5();
    setMuted(true, false);

    // 1. Intentional manual reply playback (Hub user_initiated: true + attempt_id).
    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_manual_reply',
      stream_id: 1,
      generation: 30,
      kind: 'reply',
      attempt_id: 'att_user_click_1',
      user_initiated: true,
      audio: defaultAudioFormat(),
      start_seq: 0,
      message_ids: ['msg-manual-1'],
    });
    socket.receivePlaybackFrame(1, 30, 0);
    socket.receiveControl({
      type: 'playback.end',
      epoch: 1,
      playback_id: 'pb_manual_reply',
      generation: 30,
      reason: 'generated',
      last_sent_seq: 0,
    });
    audio.renderFrame(30, 0);

    // 2. Foreground dialogue: receipt.
    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_fg_receipt',
      stream_id: 2,
      generation: 31,
      kind: 'receipt',
      audio: defaultAudioFormat(),
      start_seq: 0,
    });
    socket.receivePlaybackFrame(1, 31, 0);
    socket.receiveControl({
      type: 'playback.end',
      epoch: 1,
      playback_id: 'pb_fg_receipt',
      generation: 31,
      reason: 'generated',
      last_sent_seq: 0,
    });
    audio.renderFrame(31, 0);

    // 3. Foreground dialogue: clarification.
    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_fg_clarify',
      stream_id: 3,
      generation: 32,
      kind: 'clarification',
      audio: defaultAudioFormat(),
      start_seq: 0,
    });
    socket.receivePlaybackFrame(1, 32, 0);
    socket.receiveControl({
      type: 'playback.end',
      epoch: 1,
      playback_id: 'pb_fg_clarify',
      generation: 32,
      reason: 'generated',
      last_sent_seq: 0,
    });
    audio.renderFrame(32, 0);

    expect(audio.enqueuedFrames.map((f) => f.generation)).toEqual([30, 31, 32]);
    const completed = socket
      .sentControls()
      .filter((m) => m.type === 'playback.ack' && m.status === 'completed');
    expect(completed.map((m) => m.playback_id)).toEqual([
      'pb_manual_reply',
      'pb_fg_receipt',
      'pb_fg_clarify',
    ]);
    expect(socket.sentControls().filter((m) => m.type === 'session.cancel')).toHaveLength(0);

    controller.destroyForTests();
  });
});
