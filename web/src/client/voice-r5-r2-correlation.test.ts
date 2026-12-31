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
 * Red->Green R2 proofs for R5 browser mute defense positive correlation:
 * 1. Unrelated unsettled utterance (uncertainUtteranceIds) must NOT permit
 *    automatic reply or catchup_recap at start OR on mid-flight mute.
 * 2. Overlapping active input (activeUtteranceId) must NOT permit automatic
 *    reply or catchup_recap at start OR on mid-flight mute.
 * 3. Stale manual attempt (mismatched/missing attempt_id, failed/superseded
 *    attempt, or different message_id) must NOT permit unrelated automatic
 *    reply playback.
 * 4. Positive correlation preserves genuine card Play (matching attempt_id),
 *    Hub-signalled foreground catchup_recap and spoken reply (user_initiated:
 *    true, including AFTER utterance settlement), and foreground dialogue
 *    (receipt, clarification).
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

class R5R2AudioEngine {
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

class R5R2Socket {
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
      owner_user_id: 'u-r5-r2',
      installation_id: store.getState().installationId,
      device_label: 'Synthetic R5-R2 Browser',
      allow_announcements: true,
      muted,
      revision: store.getState().deviceRevision + 1,
    },
    false
  );
}

async function connectR5R2(): Promise<{
  controller: VoiceController;
  socket: R5R2Socket;
  audio: R5R2AudioEngine;
}> {
  const audio = new R5R2AudioEngine();
  let socket!: R5R2Socket;
  const controller = new VoiceController({
    audioEngine: audio as unknown as VoiceAudioEngine,
    wsOptions: {
      url: 'ws://localhost:8080/api/v1/voice/ws',
      wsFactory: (url, protocols) => {
        socket = new R5R2Socket(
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
    session_id: 'vs_r5_r2',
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

type ControllerInternals = {
  uncertainUtteranceIds: string[];
  activeUtteranceId: string | null;
  cardPlayStates: Record<
    string,
    {
      phase: string;
      attemptId: string | null;
      attemptSeq: number;
      failureCount: number;
      message: string | null;
      canRetry: boolean;
      rendition: null;
    }
  >;
  failedAttemptIds: Set<string>;
  supersededAttemptIds: Set<string>;
};

describe('R5 R2 browser mute defense: positive correlation and negative controls', () => {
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

  it('unrelated unsettled utterance (uncertainUtteranceIds) must NOT permit automatic reply or catchup_recap at start OR on mid-flight mute', async () => {
    for (const kind of ['reply', 'catchup_recap'] as const) {
      // A) Muted at start while an unrelated utterance is unsettled
      const startH = await connectR5R2();
      setMuted(true);
      (startH.controller as unknown as ControllerInternals).uncertainUtteranceIds = [
        'utt_unrelated_1',
      ];

      startH.socket.receiveControl({
        type: 'playback.start',
        epoch: 1,
        playback_id: `pb_unsettled_start_${kind}`,
        stream_id: 1,
        generation: 10,
        kind,
        audio: defaultAudioFormat(),
        start_seq: 0,
        message_ids: kind === 'reply' ? ['msg_auto_1'] : ['msg_auto_1', 'msg_auto_2'],
      });
      startH.socket.receivePlaybackFrame(1, 10, 0);

      expect(startH.audio.enqueuedFrames).toHaveLength(0);
      expect(
        startH.socket
          .sentControls()
          .filter((m) => m.type === 'session.cancel' && m.reason === 'device_muted')
      ).toHaveLength(1);
      startH.controller.destroyForTests();

      // B) Started unmuted while unrelated utterance is unsettled, then muted mid-flight
      const midH = await connectR5R2();
      setMuted(false);
      (midH.controller as unknown as ControllerInternals).uncertainUtteranceIds = [
        'utt_unrelated_2',
      ];

      midH.socket.receiveControl({
        type: 'playback.start',
        epoch: 1,
        playback_id: `pb_unsettled_mid_${kind}`,
        stream_id: 1,
        generation: 11,
        kind,
        audio: defaultAudioFormat(),
        start_seq: 0,
        message_ids: kind === 'reply' ? ['msg_auto_3'] : ['msg_auto_3', 'msg_auto_4'],
      });
      midH.socket.receivePlaybackFrame(1, 11, 0);
      expect(midH.audio.enqueuedFrames).toHaveLength(1);

      setMuted(true);
      midH.socket.receivePlaybackFrame(1, 11, 1);

      expect(midH.audio.enqueuedFrames).toHaveLength(1);
      expect(midH.controller.getState().playbackActive).toBe(false);
      expect(
        midH.socket
          .sentControls()
          .filter((m) => m.type === 'session.cancel' && m.reason === 'device_muted')
      ).toHaveLength(1);
      expect(
        midH.socket
          .sentControls()
          .filter((m) => m.type === 'playback.ack' && m.status === 'completed')
      ).toHaveLength(0);
      midH.controller.destroyForTests();
    }
  });

  it('overlapping active input (activeUtteranceId) must NOT permit automatic reply or catchup_recap at start OR on mid-flight mute', async () => {
    for (const kind of ['reply', 'catchup_recap'] as const) {
      // A) Muted at start with active input
      const startH = await connectR5R2();
      setMuted(true);
      (startH.controller as unknown as ControllerInternals).activeUtteranceId = 'utt_active_1';

      startH.socket.receiveControl({
        type: 'playback.start',
        epoch: 1,
        playback_id: `pb_overlap_start_${kind}`,
        stream_id: 1,
        generation: 20,
        kind,
        audio: defaultAudioFormat(),
        start_seq: 0,
        message_ids: kind === 'reply' ? ['msg_ov_1'] : ['msg_ov_1', 'msg_ov_2'],
      });
      startH.socket.receivePlaybackFrame(1, 20, 0);

      expect(startH.audio.enqueuedFrames).toHaveLength(0);
      expect(
        startH.socket
          .sentControls()
          .filter((m) => m.type === 'session.cancel' && m.reason === 'device_muted')
      ).toHaveLength(1);
      startH.controller.destroyForTests();

      // B) Started unmuted with active input, then muted mid-flight
      const midH = await connectR5R2();
      setMuted(false);
      (midH.controller as unknown as ControllerInternals).activeUtteranceId = 'utt_active_2';

      midH.socket.receiveControl({
        type: 'playback.start',
        epoch: 1,
        playback_id: `pb_overlap_mid_${kind}`,
        stream_id: 1,
        generation: 21,
        kind,
        audio: defaultAudioFormat(),
        start_seq: 0,
        message_ids: kind === 'reply' ? ['msg_ov_3'] : ['msg_ov_3', 'msg_ov_4'],
      });
      midH.socket.receivePlaybackFrame(1, 21, 0);
      expect(midH.audio.enqueuedFrames).toHaveLength(1);

      setMuted(true);
      midH.socket.receivePlaybackFrame(1, 21, 1);

      expect(midH.audio.enqueuedFrames).toHaveLength(1);
      expect(midH.controller.getState().playbackActive).toBe(false);
      expect(
        midH.socket
          .sentControls()
          .filter((m) => m.type === 'session.cancel' && m.reason === 'device_muted')
      ).toHaveLength(1);
      midH.controller.destroyForTests();
    }
  });

  it('stale or mismatched manual attempt must NOT grant permission to unrelated automatic reply playback', async () => {
    const { controller, socket, audio } = await connectR5R2();
    setMuted(true);

    const internals = controller as unknown as ControllerInternals;
    // Live manual play preparing for msg_1 with attemptId att_live_1
    internals.cardPlayStates['msg_1'] = {
      phase: 'preparing',
      attemptId: 'att_live_1',
      attemptSeq: 1,
      failureCount: 0,
      message: null,
      canRetry: false,
      rendition: null,
    };
    internals.failedAttemptIds.add('att_failed_old');
    internals.supersededAttemptIds.add('att_superseded_old');

    // 1. Automatic reply for the SAME message_id (msg_1) with NO attempt_id and NO user_initiated -> MUST cancel!
    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_auto_same_msg',
      stream_id: 1,
      generation: 30,
      kind: 'reply',
      audio: defaultAudioFormat(),
      start_seq: 0,
      message_ids: ['msg_1'],
    });
    socket.receivePlaybackFrame(1, 30, 0);

    // 2. Automatic reply for a DIFFERENT message_id (msg_2) -> MUST cancel!
    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_auto_other_msg',
      stream_id: 2,
      generation: 31,
      kind: 'reply',
      audio: defaultAudioFormat(),
      start_seq: 0,
      message_ids: ['msg_2'],
    });
    socket.receivePlaybackFrame(1, 31, 0);

    // 3. Stale failed/superseded attempt_id -> MUST drop with 0 frames!
    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_stale_failed',
      stream_id: 3,
      generation: 32,
      kind: 'reply',
      attempt_id: 'att_failed_old',
      audio: defaultAudioFormat(),
      start_seq: 0,
      message_ids: ['msg_1'],
    });
    socket.receivePlaybackFrame(1, 32, 0);

    // 4. Uncorrelated attempt_id (never requested by client, no user_initiated) -> MUST cancel!
    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_uncorrelated_attempt',
      stream_id: 4,
      generation: 33,
      kind: 'reply',
      attempt_id: 'att_unknown_999',
      audio: defaultAudioFormat(),
      start_seq: 0,
      message_ids: ['msg_3'],
    });
    socket.receivePlaybackFrame(1, 33, 0);

    expect(audio.enqueuedFrames).toHaveLength(0);
    const cancels = socket
      .sentControls()
      .filter((m) => m.type === 'session.cancel' && m.reason === 'device_muted');
    expect(cancels.map((c) => c.playback_id)).toEqual([
      'pb_auto_same_msg',
      'pb_auto_other_msg',
      'pb_uncorrelated_attempt',
    ]);

    controller.destroyForTests();
  });

  it('preserves positively correlated card Play, Hub-signalled foreground catchup_recap & spoken reply (including after utterance settlement), and foreground dialogue when muted', async () => {
    const { controller, socket, audio } = await connectR5R2();
    setMuted(true);

    // Utterance already settled (uncertainUtteranceIds is empty, activeUtteranceId is null).
    const internals = controller as unknown as ControllerInternals;
    internals.uncertainUtteranceIds = [];
    internals.activeUtteranceId = null;

    // 1. Genuine card Play positively correlated to live cardPlayStates['msg_card_1'].attemptId
    internals.cardPlayStates['msg_card_1'] = {
      phase: 'preparing',
      attemptId: 'att_card_ok',
      attemptSeq: 1,
      failureCount: 0,
      message: null,
      canRetry: false,
      rendition: null,
    };
    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_card_ok',
      stream_id: 1,
      generation: 40,
      kind: 'reply',
      attempt_id: 'att_card_ok',
      audio: defaultAudioFormat(),
      start_seq: 0,
      message_ids: ['msg_card_1'],
    });
    socket.receivePlaybackFrame(1, 40, 0);
    socket.receiveControl({
      type: 'playback.end',
      epoch: 1,
      playback_id: 'pb_card_ok',
      generation: 40,
      reason: 'generated',
      last_sent_seq: 0,
    });
    audio.renderFrame(40, 0);

    // 2. Genuine foreground-requested catchup_recap (Hub sets user_initiated: true, even after utterance settled)
    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_fg_recap_ok',
      stream_id: 2,
      generation: 41,
      kind: 'catchup_recap',
      user_initiated: true,
      audio: defaultAudioFormat(),
      start_seq: 0,
      message_ids: ['msg_r1', 'msg_r2'],
    });
    socket.receivePlaybackFrame(1, 41, 0);
    socket.receiveControl({
      type: 'playback.end',
      epoch: 1,
      playback_id: 'pb_fg_recap_ok',
      generation: 41,
      reason: 'generated',
      last_sent_seq: 0,
    });
    audio.renderFrame(41, 0);

    // 3. Genuine spoken reply (Hub sets user_initiated: true, no attempt_id, even after utterance settled)
    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_spoken_reply_ok',
      stream_id: 3,
      generation: 42,
      kind: 'reply',
      user_initiated: true,
      audio: defaultAudioFormat(),
      start_seq: 0,
      message_ids: ['msg_spoken_1'],
    });
    socket.receivePlaybackFrame(1, 42, 0);
    socket.receiveControl({
      type: 'playback.end',
      epoch: 1,
      playback_id: 'pb_spoken_reply_ok',
      generation: 42,
      reason: 'generated',
      last_sent_seq: 0,
    });
    audio.renderFrame(42, 0);

    // 4. Foreground dialogue (receipt)
    socket.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_fg_receipt_ok',
      stream_id: 4,
      generation: 43,
      kind: 'receipt',
      audio: defaultAudioFormat(),
      start_seq: 0,
    });
    socket.receivePlaybackFrame(1, 43, 0);
    socket.receiveControl({
      type: 'playback.end',
      epoch: 1,
      playback_id: 'pb_fg_receipt_ok',
      generation: 43,
      reason: 'generated',
      last_sent_seq: 0,
    });
    audio.renderFrame(43, 0);

    expect(audio.enqueuedFrames.map((f) => f.generation)).toEqual([40, 41, 42, 43]);
    const completed = socket
      .sentControls()
      .filter((m) => m.type === 'playback.ack' && m.status === 'completed');
    expect(completed.map((m) => m.playback_id)).toEqual([
      'pb_card_ok',
      'pb_fg_recap_ok',
      'pb_spoken_reply_ok',
      'pb_fg_receipt_ok',
    ]);
    expect(socket.sentControls().filter((m) => m.type === 'session.cancel')).toHaveLength(0);

    controller.destroyForTests();
  });
});
