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

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  FrameFlags,
  FrameKind,
  defaultAudioFormat,
  encodeAudioFrame,
  type AudioFormat,
} from './voice-protocol.js';
import {
  BrowserVoiceAudioEngine,
  VoiceAudioError,
  type VoiceAudioCaptureSession,
  type VoiceAudioEngine,
  type VoicePlaybackFrameOptions,
  type VoicePlaybackRenderedMeta,
} from './voice-audio.js';
import { VoiceController, getVoiceController } from './voice-controller.js';
import {
  getVoiceProactiveStore,
  resetVoiceProactiveStoreForTests,
  type VoiceProactiveWakeDetail,
} from './voice-proactive.js';
import { stateManager } from './state.js';
import {
  loadVoiceController,
  resetVoiceLoaderForTests,
  teardownVoiceControllerIfLoaded,
  type VoiceControllerModule,
} from './voice-controller-loader.js';
import {
  getEffectiveVoiceMode,
  getVoicePreferences,
  publishVoiceExperimentChanged,
  requestVoiceMicOff,
  resetVoiceEventsStateForTests,
  setVoiceCapabilities,
  setVoicePreferences,
  setVoiceTurnDetection,
} from './voice-events.js';
import {
  VOICE_MODE_FLAG,
  resetServerFlagStateForTests,
  setServerFlags,
} from '../utils/feature-flags.js';

class FakeMediaStreamTrack {
  stopped = false;
  label = '';
  muted = false;
  readyState = 'live';
  private listeners = new Map<string, Set<() => void>>();
  stop = vi.fn(() => {
    this.stopped = true;
  });
  addEventListener(type: string, cb: () => void): void {
    if (!this.listeners.has(type)) this.listeners.set(type, new Set());
    this.listeners.get(type)!.add(cb);
  }
  removeEventListener(type: string, cb: () => void): void {
    this.listeners.get(type)?.delete(cb);
  }
  dispatch(type: string): void {
    for (const cb of this.listeners.get(type) ?? []) cb();
  }
  dispatchEnded(): void {
    for (const cb of this.listeners.get('ended') ?? []) cb();
  }
}

class FakeMediaStream {
  readonly tracks: FakeMediaStreamTrack[];
  constructor(trackCount = 1) {
    this.tracks = Array.from({ length: trackCount }, () => new FakeMediaStreamTrack());
  }
  getTracks(): FakeMediaStreamTrack[] {
    return this.tracks;
  }
  getAudioTracks(): FakeMediaStreamTrack[] {
    return this.tracks;
  }
}

class FakeAudioEngine implements VoiceAudioEngine {
  streamsCreated: FakeMediaStream[] = [];
  flushedMinGenerations: number[] = [];
  enqueuedFrames: Array<{ generation: number; seq: number }> = [];
  enqueuedFrameOptions: Array<VoicePlaybackFrameOptions | undefined> = [];
  beganAttempts: Array<{ generation: number; isCue?: boolean | undefined }> = [];
  endedAttempts: Array<number | undefined> = [];
  disposed = false;
  emitPcm: ((pcm: Uint8Array, meta?: { sourcePeak?: number }) => void) | null = null;
  renderedCallback:
    | ((
        generation: number,
        seq: number,
        queueDepth?: number,
        meta?: VoicePlaybackRenderedMeta
      ) => void)
    | null = null;
  acquireImpl: (() => Promise<MediaStream>) | null = null;

  async acquireMicrophone(): Promise<MediaStream> {
    if (this.acquireImpl) return this.acquireImpl();
    const s = new FakeMediaStream(1);
    this.streamsCreated.push(s);
    return s as unknown as MediaStream;
  }

  stopMediaStream(stream: MediaStream | null | undefined): void {
    if (!stream) return;
    for (const t of stream.getTracks()) {
      t.stop();
    }
  }

  startCaptureWorklet(
    stream: MediaStream,
    _format: AudioFormat,
    onPcmFrame: (pcm: Uint8Array, meta?: { sourcePeak?: number }) => void
  ): Promise<VoiceAudioCaptureSession> {
    this.emitPcm = onPcmFrame;
    return Promise.resolve({
      stop: () => {
        this.emitPcm = null;
        this.stopMediaStream(stream);
      },
    });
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
    this.enqueuedFrameOptions.push(options);
    this.renderedCallback = onRendered;
    return Promise.resolve();
  }

  beginPlaybackAttempt(generation: number, options?: VoicePlaybackFrameOptions): void {
    this.beganAttempts.push({ generation, isCue: options?.isCue });
  }

  endPlaybackAttempt(generation?: number): void {
    this.endedAttempts.push(generation);
  }

  underrunListener: ((generation?: number) => void) | null = null;
  setUnderrunListener(listener: ((generation?: number) => void) | null): void {
    this.underrunListener = listener;
  }

  gapListener: ((durationMs: number, generation?: number) => void) | null = null;
  setGapListener(listener: ((durationMs: number, generation?: number) => void) | null): void {
    this.gapListener = listener;
  }

  interruptionListener: (() => void) | null = null;
  setOutputInterruptionListener(listener: (() => void) | null): void {
    this.interruptionListener = listener;
  }

  outputRunning = true;
  isOutputRunning(): boolean {
    return this.outputRunning;
  }

  queueDropListener: ((total: number) => void) | null = null;
  setQueueDropListener(listener: ((total: number) => void) | null): void {
    this.queueDropListener = listener;
  }

  flushPlayback(minGeneration: number): void {
    this.flushedMinGenerations.push(minGeneration);
  }

  dispose(): void {
    this.disposed = true;
  }
}

class MockSocket {
  static readonly OPEN = 1;
  static readonly CLOSED = 3;
  binaryType: BinaryType = 'arraybuffer';
  readyState = MockSocket.OPEN;
  protocols: string[] = [];
  sent: Array<string | ArrayBuffer> = [];
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  onclose: ((ev: CloseEvent) => void) | null = null;

  send(data: string | ArrayBuffer): void {
    this.sent.push(data);
  }

  close(code = 1000, reason = ''): void {
    this.readyState = MockSocket.CLOSED;
    this.onclose?.({ code, reason } as CloseEvent);
  }

  completeHandshake(epoch = 1, sessionId = 'vs_sim_1', capabilities?: string[]): void {
    this.readyState = MockSocket.OPEN;
    this.onopen?.(new Event('open'));
    this.onmessage?.({
      data: JSON.stringify({
        v: 1,
        type: 'session.ready',
        session_id: sessionId,
        epoch,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        capabilities: ['spoken_confirm_v1', ...(capabilities ?? [])],
      }),
    } as MessageEvent);
  }

  receive(data: string | ArrayBuffer): void {
    this.onmessage?.({ data } as MessageEvent);
  }

  drop(code = 1006, reason = ''): void {
    this.readyState = MockSocket.CLOSED;
    this.onclose?.({ code, reason } as CloseEvent);
  }
}

describe('VoiceController', () => {
  const controllers: VoiceController[] = [];

  function createHarness(opts: { memoryEnabled?: () => boolean; autoHandshake?: boolean } = {}) {
    const audio = new FakeAudioEngine();
    const sockets: MockSocket[] = [];
    const controller = new VoiceController({
      audioEngine: audio,
      ...(opts.memoryEnabled ? { memoryEnabled: opts.memoryEnabled } : {}),
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (_url, protocols) => {
          const s = new MockSocket();
          s.protocols = [...protocols];
          sockets.push(s);
          if (opts.autoHandshake !== false) {
            queueMicrotask(() => s.completeHandshake());
          }
          return s as unknown as WebSocket;
        },
      },
    });
    controllers.push(controller);
    return { controller, audio, sockets };
  }

  afterEach(() => {
    while (controllers.length > 0) {
      controllers.pop()!.destroyForTests();
    }
  });

  describe('explicit disconnect', () => {
    it('stops active capture, discards speech, keeps receipts and never reconnects', async () => {
      const { controller, sockets } = createHarness();
      await controller.beginPushToTalk();
      expect(controller.getState().micState).not.toBe('mic_off');
      controller.disconnect();
      const state = controller.getState();
      expect(state.micState).toBe('mic_off');
      expect(state.connectionState).toBe('disconnected');
      expect(state.error).toBeNull();
      expect(sockets).toHaveLength(1);
      const sent = sockets[0].sent
        .filter((m): m is string => typeof m === 'string')
        .map((m) => (JSON.parse(m) as { type: string }).type);
      expect(sent).not.toContain('input.end');
      expect(sent).toContain('session.close');
    });

    it('closes an idle connection with the microphone off, then reconnects without mic', async () => {
      const { controller, audio, sockets } = createHarness();
      await controller.connect();
      expect(controller.getState().connectionState).toBe('connected');
      controller.disconnect();
      expect(controller.getState().connectionState).toBe('disconnected');
      await controller.connect();
      expect(controller.getState().connectionState).toBe('connected');
      expect(sockets).toHaveLength(2);
      expect(audio.streamsCreated).toHaveLength(0);
    });
  });

  describe('ordinary idle_timeout close', () => {
    const closeFrame = (reason?: string) =>
      JSON.stringify({
        v: 1,
        type: 'session.close',
        epoch: 1,
        code: 'idle_timeout',
        ...(reason ? { reason } : {}),
      });

    it('returns to neutral mic-off with reconnect guidance and no error', async () => {
      const { controller, sockets } = createHarness();
      await controller.beginPushToTalk();
      controller.endPushToTalk('release', 'discard');
      sockets[0].receive(closeFrame());
      sockets[0].drop(1000, '');
      const state = controller.getState();
      expect(state.error).toBeNull();
      expect(state.micState).toBe('mic_off');
      expect(state.connectionState).toBe('disconnected');
      expect(state.micOffReason).toBe(
        'Voice session timed out while idle. Select the microphone to reconnect.'
      );
      expect(sockets).toHaveLength(1);
    });

    it('keeps an accepted receipt while showing the neutral state', async () => {
      const { controller, sockets } = createHarness();
      await controller.beginPushToTalk();
      controller.endPushToTalk('release', 'commit');
      const utt = sockets[0].sent
        .filter((m): m is string => typeof m === 'string')
        .map((m) => JSON.parse(m) as { type: string; utterance_id?: string })
        .find((m) => m.type === 'input.start')!.utterance_id;
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'tool.result',
          epoch: 1,
          request_id: 'req_i',
          utterance_id: utt,
          outcome: 'accepted',
          message_id: 'msg_i',
        })
      );
      sockets[0].receive(closeFrame());
      sockets[0].drop(1000, '');
      const state = controller.getState();
      expect(state.error).toBeNull();
      expect(state.receipts).toHaveLength(1);
    });

    it('keeps an actionable error that preceded the close', async () => {
      const { controller, sockets } = createHarness();
      await controller.beginPushToTalk();
      controller.endPushToTalk('release', 'discard');
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'session.error',
          epoch: 1,
          code: 'provider_error',
          message: 'upstream failed',
          recoverable: false,
        })
      );
      const before = controller.getState().error?.message;
      expect(before).toBeTruthy();
      sockets[0].receive(closeFrame());
      sockets[0].drop(1000, '');
      expect(controller.getState().error?.message).toBe(before);
    });

    it('does not treat a session.error idle_timeout as an error', async () => {
      const { controller, sockets } = createHarness();
      await controller.beginPushToTalk();
      controller.endPushToTalk('release', 'discard');
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'session.error',
          epoch: 1,
          code: 'idle_timeout',
          message: 'idle',
          recoverable: true,
        })
      );
      expect(controller.getState().error).toBeNull();
    });

    it('warns about uncertain delivery instead of neutral idle copy', async () => {
      const { controller, sockets } = createHarness();
      await controller.beginPushToTalk();
      controller.endPushToTalk('release', 'commit');
      sockets[0].receive(closeFrame());
      sockets[0].drop(1000, '');
      const state = controller.getState();
      expect(state.error?.message).toContain('confirm delivery before trying again');
      expect(state.micOffReason ?? '').not.toContain('timed out while idle');
    });

    it('warns when idle_timeout interrupts an in-flight turn', async () => {
      const { controller, sockets } = createHarness();
      await controller.beginPushToTalk();
      controller.endPushToTalk('release', 'discard');
      sockets[0].receive(closeFrame('idle_timeout_in_flight_turn'));
      sockets[0].drop(1000, 'idle_timeout_in_flight_turn');
      expect(controller.getState().error?.message).toMatch(/receipt/i);
    });
  });

  describe('default disconnect copy follows turn and receipt state', () => {
    const toolResult = (utterance: string, request: string, outcome = 'accepted') =>
      JSON.stringify({
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: request,
        utterance_id: utterance,
        outcome,
        ...(outcome === 'accepted' ? { message_id: `msg_${request}` } : {}),
      });
    const utteranceOf = (sock: MockSocket, nth: number): string =>
      sock.sent
        .filter((m): m is string => typeof m === 'string')
        .map((s) => JSON.parse(s) as { type: string; utterance_id?: string })
        .filter((m) => m.type === 'input.start')[nth].utterance_id!;

    it('keeps an accepted receipt and does not suggest resending', async () => {
      const { controller, sockets } = createHarness();
      await controller.beginPushToTalk();
      controller.endPushToTalk('release', 'commit');
      sockets[0].receive(toolResult(utteranceOf(sockets[0], 0), 'req_1'));
      sockets[0].drop(1006, 'network_drop');
      const state = controller.getState();
      expect(state.error?.message).toContain('no need to resend');
      expect(state.receipts).toHaveLength(1);
    });

    it('asks to check delivery for a committed turn without a receipt', async () => {
      const { controller, sockets } = createHarness();
      await controller.beginPushToTalk();
      controller.endPushToTalk('release', 'commit');
      sockets[0].drop(1006, 'network_drop');
      expect(controller.getState().error?.message).toContain(
        'confirm delivery before trying again'
      );
    });

    it('says discarded only for an active unsent capture', async () => {
      const { controller, sockets } = createHarness();
      await controller.beginPushToTalk();
      sockets[0].drop(1006, 'network_drop');
      expect(controller.getState().error?.message).toContain('was discarded');
    });

    it('shows a neutral message when idle', async () => {
      const { controller, sockets } = createHarness();
      await controller.beginPushToTalk();
      controller.endPushToTalk('release', 'discard');
      sockets[0].drop(1006, 'network_drop');
      const message = controller.getState().error?.message ?? '';
      expect(message).toContain('Voice connection lost');
      expect(message).not.toMatch(/discarded|already sent|confirm delivery/);
    });

    it('does not report accepted when the newest turn was denied and an older turn is accepted later', async () => {
      const { controller, sockets } = createHarness();
      await controller.beginPushToTalk();
      controller.endPushToTalk('release', 'commit');
      await controller.beginPushToTalk();
      controller.endPushToTalk('release', 'commit');
      sockets[0].receive(toolResult(utteranceOf(sockets[0], 1), 'req_2', 'denied'));
      sockets[0].receive(toolResult(utteranceOf(sockets[0], 0), 'req_1'));
      sockets[0].drop(1006, 'network_drop');
      const message = controller.getState().error?.message ?? '';
      expect(message).not.toContain('already sent');
      expect(message).not.toContain('confirm delivery');
    });

    it('clears uncertain and accepted turn state on account teardown', async () => {
      const { controller, sockets } = createHarness();
      await controller.beginPushToTalk();
      controller.endPushToTalk('release', 'commit');
      controller.teardown('account_teardown');
      await controller.beginPushToTalk();
      sockets[sockets.length - 1].drop(1006, 'network_drop');
      const message = controller.getState().error?.message ?? '';
      expect(message).not.toContain('confirm delivery');
      expect(message).toContain('was discarded');
    });

    it('does not let a prior accepted turn mask a newer uncertain turn', async () => {
      const { controller, sockets } = createHarness();
      await controller.beginPushToTalk();
      controller.endPushToTalk('release', 'commit');
      sockets[0].receive(toolResult(utteranceOf(sockets[0], 0), 'req_1'));
      await controller.beginPushToTalk();
      controller.endPushToTalk('release', 'commit');
      sockets[0].drop(1006, 'network_drop');
      const message = controller.getState().error?.message ?? '';
      expect(message).toContain('confirm delivery before trying again');
      expect(message).not.toContain('already sent');
    });
  });

  it('completes full simulated PTT round trip: Mic off -> On device -> Sending -> commit -> receipt + caption + playback.ack', async () => {
    const { controller, audio, sockets } = createHarness();
    const states: string[] = [];
    controller.subscribe((s) => states.push(s.micState));

    await controller.beginPushToTalk();
    expect(states).toContain('mic_off');
    expect(states).toContain('on_device');
    expect(controller.getState().micState).toBe('sending');

    // Emit 2 PCM16 capture frames
    audio.emitPcm?.(new Uint8Array(960));
    audio.emitPcm?.(new Uint8Array(960));

    // Release -> commit & stop tracks immediately
    controller.endPushToTalk('release', 'commit');
    expect(controller.getState().micState).toBe('mic_off');
    expect(audio.streamsCreated[0].tracks[0].stop).toHaveBeenCalledTimes(1);

    const sock = sockets[0];
    const jsonMsgs = sock.sent
      .filter((m): m is string => typeof m === 'string')
      .map((s) => JSON.parse(s) as { type: string; disposition?: string; reason?: string });
    const binMsgs = sock.sent.filter((m): m is ArrayBuffer => m instanceof ArrayBuffer);
    expect(binMsgs).toHaveLength(2);
    expect(jsonMsgs.some((m) => m.type === 'input.start')).toBe(true);
    expect(
      jsonMsgs.some(
        (m) => m.type === 'input.end' && m.disposition === 'commit' && m.reason === 'release'
      )
    ).toBe(true);

    // Hub sends tool.result, caption.update, playback.start, 2 playback frames, playback.end
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_1',
        outcome: 'accepted',
        message_id: 'msg_1',
        recipient: 'sim-agent',
        project: 'sim-project',
      })
    );
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'span_1',
        seq: 1,
        text: 'Sent to sim-agent.',
        final: true,
      })
    );
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_1',
        stream_id: 1,
        generation: 1,
        kind: 'receipt',
        audio: defaultAudioFormat(),
        total_frames: 2,
        start_seq: 0,
      })
    );
    for (let seq = 0; seq < 2; seq++) {
      sock.receive(
        encodeAudioFrame({
          version: 1,
          kind: FrameKind.Playback,
          flags: 0,
          streamId: 1,
          epoch: 1,
          generation: 1,
          sequence: seq,
          payload: new Uint8Array(960),
        })
      );
    }
    sock.receive(
      JSON.stringify({
        v: 1,
        type: 'playback.end',
        epoch: 1,
        playback_id: 'pb_1',
        generation: 1,
        reason: 'generated',
        last_sent_seq: 1,
      })
    );

    expect(controller.getState().receipts).toHaveLength(1);
    expect(controller.getState().captions).toHaveLength(1);
    expect(audio.enqueuedFrames).toHaveLength(2);
    expect(controller.getState().playbackActive).toBe(true);

    // Worklet renders frames 0 and 1 -> playback.ack(completed)
    audio.renderedCallback?.(1, 0);
    audio.renderedCallback?.(1, 1);

    expect(controller.getState().playbackActive).toBe(false);
    const ackMsgs = sock.sent
      .filter((m): m is string => typeof m === 'string')
      .map((s) => JSON.parse(s) as { type: string; status?: string; seq?: number })
      .filter((m) => m.type === 'playback.ack');
    expect(ackMsgs.some((m) => m.status === 'completed' && m.seq === 1)).toBe(true);
  });

  it('stops all MediaStreamTracks immediately on every cancel/blur/visibility/mic-off/transport-loss trigger while preserving pending reply cards', async () => {
    const { controller, audio, sockets } = createHarness();
    await controller.connect();

    // Deliver two reply cards out of arrival order -> must sort by arrival_seq
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_2',
        sender: 'agent-b',
        project: 'proj',
        summary: 'Second reply',
        arrival_seq: 2,
        playback_state: 'pending',
      })
    );
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_1',
        sender: 'agent-a',
        project: 'proj',
        summary: 'First reply',
        arrival_seq: 1,
        playback_state: 'pending',
      })
    );
    expect(controller.getState().replyCards.map((c) => c.message_id)).toEqual(['msg_1', 'msg_2']);

    // 1. Window blur
    await controller.beginPushToTalk();
    window.dispatchEvent(new Event('blur'));
    expect(controller.getState().micState).toBe('mic_off');
    expect(audio.streamsCreated.at(-1)!.tracks[0].stop).toHaveBeenCalledTimes(1);
    expect(controller.getState().replyCards).toHaveLength(2);

    // 2. Visibility hidden
    await controller.beginPushToTalk();
    Object.defineProperty(document, 'visibilityState', { value: 'hidden', configurable: true });
    document.dispatchEvent(new Event('visibilitychange'));
    Object.defineProperty(document, 'visibilityState', { value: 'visible', configurable: true });
    expect(controller.getState().micState).toBe('mic_off');
    expect(audio.streamsCreated.at(-1)!.tracks[0].stop).toHaveBeenCalledTimes(1);
    expect(controller.getState().replyCards).toHaveLength(2);

    // 3. Header VOICE_REQUEST_MIC_OFF_EVENT
    await controller.beginPushToTalk();
    requestVoiceMicOff();
    expect(controller.getState().micState).toBe('mic_off');
    expect(audio.streamsCreated.at(-1)!.tracks[0].stop).toHaveBeenCalledTimes(1);
    expect(controller.getState().replyCards).toHaveLength(2);

    // 4. Pointer cancel / Escape / lostpointercapture / view disconnect
    await controller.beginPushToTalk();
    controller.cancelActiveInput('focus_lost');
    expect(controller.getState().micState).toBe('mic_off');
    expect(audio.streamsCreated.at(-1)!.tracks[0].stop).toHaveBeenCalledTimes(1);
    expect(controller.getState().replyCards).toHaveLength(2);

    // 5. Transport loss drops capture, discards outbound frames, preserves reply cards, does NOT auto-resume
    await controller.beginPushToTalk();
    const sentBeforeDrop = sockets[0].sent.length;
    sockets[0].drop(1006, 'network_drop');
    expect(controller.getState().micState).toBe('mic_off');
    expect(audio.streamsCreated.at(-1)!.tracks[0].stop).toHaveBeenCalledTimes(1);
    expect(controller.getState().replyCards).toHaveLength(2);
    expect(controller.getState().error?.kind).toBe('transport');
    // Late PCM frame after drop is ignored (zero buffering)
    audio.emitPcm?.(new Uint8Array(960));
    expect(sockets[0].sent.length).toBe(sentBeforeDrop);
    // No automatic reconnect socket spawned
    expect(sockets).toHaveLength(1);
  });

  it('stops tracks immediately if getUserMedia resolves after cancellation', async () => {
    const { controller, audio } = createHarness();
    let resolveMedia!: (stream: MediaStream) => void;
    const lateStream = new FakeMediaStream(2);
    audio.acquireImpl = () =>
      new Promise<MediaStream>((resolve) => {
        resolveMedia = resolve;
      });

    const startPromise = controller.beginPushToTalk();
    // User releases / cancels before getUserMedia resolves
    controller.endPushToTalk('cancel', 'discard');
    resolveMedia(lateStream as unknown as MediaStream);
    await startPromise;

    expect(controller.getState().micState).toBe('mic_off');
    expect(lateStream.tracks[0].stop).toHaveBeenCalledTimes(1);
    expect(lateStream.tracks[1].stop).toHaveBeenCalledTimes(1);
  });

  it('surfaces blocked microphone permission cleanly without entering sending state', async () => {
    const { controller, audio } = createHarness();
    audio.acquireImpl = () =>
      Promise.reject(new VoiceAudioError('permission_denied', 'Microphone access is blocked.'));

    await controller.beginPushToTalk();
    expect(controller.getState().micState).toBe('mic_off');
    expect(controller.getState().error?.kind).toBe('permission_denied');
  });

  it('flushes active playback immediately when selecting a reply card and clears state on account teardown', async () => {
    const { controller, audio, sockets } = createHarness();
    await controller.connect();

    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_card_1',
        sender: 'agent-x',
        project: 'proj',
        summary: 'Reply ready',
        arrival_seq: 1,
        playback_state: 'playing',
      })
    );
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_1',
        stream_id: 1,
        generation: 3,
        kind: 'reply',
        audio: defaultAudioFormat(),
        start_seq: 0,
      })
    );

    controller.markCardDisplayed('msg_card_1');
    controller.markCardDisplayed('msg_card_1'); // idempotent
    controller.selectCard('msg_card_1');

    expect(audio.flushedMinGenerations).toContain(4);
    expect(controller.getState().playbackActive).toBe(false);

    const cardActions = sockets[0].sent
      .filter((m): m is string => typeof m === 'string')
      .map((s) => JSON.parse(s) as { type: string; action?: string; message_id?: string })
      .filter((m) => m.type === 'card.action');
    expect(cardActions.filter((m) => m.action === 'displayed')).toHaveLength(1);
    expect(cardActions.filter((m) => m.action === 'selected')).toHaveLength(1);

    // Account teardown clears replies, receipts, captions, and closes WS
    controller.teardown('account_teardown');
    expect(controller.getState().replyCards).toHaveLength(0);
    expect(audio.disposed).toBe(true);
  });

  it('cancels active capture on window-level Escape even when the PTT button is not focused', async () => {
    const { controller, audio } = createHarness();
    await controller.beginPushToTalk();
    expect(controller.getState().micState).toBe('sending');

    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }));
    expect(controller.getState().micState).toBe('mic_off');
    expect(audio.streamsCreated[0].tracks[0].stop).toHaveBeenCalledTimes(1);
  });

  it('tears down active MediaStreamTracks via teardownVoiceControllerIfLoaded after direct import and during an in-flight lazy load', async () => {
    // 1. Direct import path (as used by <scion-page-voice>)
    resetVoiceLoaderForTests();
    const audio = new FakeAudioEngine();
    const singleton = getVoiceController({
      audioEngine: audio,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: () => {
          const s = new MockSocket();
          queueMicrotask(() => s.completeHandshake());
          return s as unknown as WebSocket;
        },
      },
    });
    await singleton.beginPushToTalk();
    expect(singleton.getState().micState).toBe('sending');

    teardownVoiceControllerIfLoaded('account_teardown');
    expect(singleton.getState().micState).toBe('mic_off');
    expect(audio.streamsCreated[0].tracks[0].stop).toHaveBeenCalledTimes(1);
    expect(audio.disposed).toBe(true);

    // 2. In-flight lazy load path: teardown fires before dynamic import() resolves
    resetVoiceLoaderForTests();
    let resolveImport!: (mod: VoiceControllerModule) => void;
    const teardownSpy = vi.fn();
    const loadPromise = loadVoiceController(
      () =>
        new Promise<VoiceControllerModule>((resolve) => {
          resolveImport = resolve;
        })
    );

    teardownVoiceControllerIfLoaded('account_teardown');
    expect(teardownSpy).not.toHaveBeenCalled();

    resolveImport({
      teardownVoiceController: teardownSpy,
    } as unknown as VoiceControllerModule);
    await loadPromise;
    expect(teardownSpy).toHaveBeenCalledWith('account_teardown');
  });

  it('prevents concurrent getUserMedia calls while acquiring and cancels capture when the audio track ends', async () => {
    const { controller, audio } = createHarness();
    let acquireCount = 0;
    let resolveFirst!: (stream: MediaStream) => void;
    const stream = new FakeMediaStream(1);
    audio.acquireImpl = () => {
      acquireCount++;
      return new Promise<MediaStream>((resolve) => {
        resolveFirst = resolve;
      });
    };

    const p1 = controller.beginPushToTalk();
    const p2 = controller.beginPushToTalk();
    expect(acquireCount).toBe(1);

    resolveFirst(stream as unknown as MediaStream);
    await Promise.all([p1, p2]);
    expect(controller.getState().micState).toBe('sending');

    // OS-level mic unplug / revocation fires track 'ended' -> cancels capture immediately
    stream.tracks[0].dispatchEnded();
    expect(controller.getState().micState).toBe('mic_off');
    expect(stream.tracks[0].stop).toHaveBeenCalledTimes(1);
  });

  it('buffers pre-connect PCM frames while WS connect is in flight and flushes them in order after input.start', async () => {
    const audio = new FakeAudioEngine();
    let socket!: MockSocket;
    const controller = new VoiceController({
      audioEngine: audio,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: () => {
          socket = new MockSocket();
          // Deliberately delay handshake so we can emit PCM frames pre-connect
          return socket as unknown as WebSocket;
        },
      },
    });

    const pttPromise = controller.beginPushToTalk();
    await vi.waitFor(() => {
      expect(controller.getState().micState).toBe('on_device');
      expect(audio.emitPcm).not.toBeNull();
    });

    // Emit 2 audio frames while WS handshake is still pending
    audio.emitPcm!(new Uint8Array([1, 2, 3, 4]));
    audio.emitPcm!(new Uint8Array([5, 6, 7, 8]));
    expect(socket.sent.filter((m) => m instanceof ArrayBuffer)).toHaveLength(0);

    // Complete handshake -> input.start is sent, then both buffered frames flush in order
    socket.completeHandshake(1, 'vs_buf_1');
    await pttPromise;

    expect(controller.getState().micState).toBe('sending');
    const jsonMsgs = socket.sent
      .filter((m): m is string => typeof m === 'string')
      .map((s) => JSON.parse(s) as Record<string, unknown>);
    expect(jsonMsgs.some((m) => m.type === 'input.start' && m.trigger === 'ptt')).toBe(true);
    const binFrames = socket.sent.filter((m): m is ArrayBuffer => m instanceof ArrayBuffer);
    expect(binFrames).toHaveLength(2);

    controller.endPushToTalk('release', 'commit');
    controller.destroyForTests();
    resetVoiceEventsStateForTests();
  });

  it('discards pre-connect buffer on late connect after release, sends no input.start, and allows next activation', async () => {
    const audio = new FakeAudioEngine();
    const sockets: MockSocket[] = [];
    const controller = new VoiceController({
      audioEngine: audio,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: () => {
          const s = new MockSocket();
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      },
    });

    const firstAttempt = controller.beginPushToTalk();
    await vi.waitFor(() => {
      expect(controller.getState().micState).toBe('on_device');
      expect(audio.emitPcm).not.toBeNull();
    });

    audio.emitPcm!(new Uint8Array([9, 9, 9, 9]));

    // User releases BEFORE WS handshake completes
    controller.endPushToTalk('release', 'commit');
    expect(controller.getState().micState).toBe('mic_off');
    expect(audio.streamsCreated[0].tracks[0].stop).toHaveBeenCalledTimes(1);

    // Late WS handshake resolves after release
    sockets[0].completeHandshake(1, 'vs_late_1');
    await firstAttempt;

    expect(controller.getState().micState).toBe('mic_off');
    const sentTypes = sockets[0].sent
      .filter((m): m is string => typeof m === 'string')
      .map((s) => (JSON.parse(s) as { type: string }).type);
    expect(sentTypes).not.toContain('input.start');
    expect(sockets[0].sent.filter((m) => m instanceof ArrayBuffer)).toHaveLength(0);

    // Next activation works cleanly
    await controller.beginPushToTalk();
    expect(controller.getState().micState).toBe('sending');
    const sentAfterNext = sockets[0].sent
      .filter((m): m is string => typeof m === 'string')
      .map((s) => (JSON.parse(s) as { type: string }).type);
    expect(sentAfterNext).toContain('input.start');

    controller.endPushToTalk('release', 'commit');
    controller.destroyForTests();
    resetVoiceEventsStateForTests();
  });

  it('discards buffered frames on WS connection error without dispatching input.start', async () => {
    const audio = new FakeAudioEngine();
    let socket!: MockSocket;
    const controller = new VoiceController({
      audioEngine: audio,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: () => {
          socket = new MockSocket();
          return socket as unknown as WebSocket;
        },
      },
    });

    const p = controller.beginPushToTalk();
    await vi.waitFor(() => {
      expect(controller.getState().micState).toBe('on_device');
      expect(audio.emitPcm).not.toBeNull();
    });
    audio.emitPcm!(new Uint8Array([1, 1, 1, 1]));

    socket.close(1006, '');
    await p;

    expect(controller.getState().micState).toBe('mic_off');
    expect(controller.getState().error?.kind).toBe('transport');
    expect(audio.streamsCreated[0].tracks[0].stop).toHaveBeenCalledTimes(1);
    expect(socket.sent.filter((m) => m instanceof ArrayBuffer)).toHaveLength(0);

    controller.destroyForTests();
    resetVoiceEventsStateForTests();
  });

  it('supports toggle-talk with trigger=toggle, survives window blur, sends live pathname, and commits on second toggle', async () => {
    setVoicePreferences({ mode: 'toggle_talk' });
    const { controller, audio, sockets } = createHarness();

    await controller.toggleTalk();
    expect(controller.getState().micState).toBe('sending');
    expect(controller.getState().activeTrigger).toBe('toggle');

    const startMsg = sockets[0].sent
      .filter((m): m is string => typeof m === 'string')
      .map((s) => JSON.parse(s) as Record<string, unknown>)
      .find((m) => m.type === 'input.start');
    expect(startMsg?.trigger).toBe('toggle');

    const activityMsg = sockets[0].sent
      .filter((m): m is string => typeof m === 'string')
      .map((s) => JSON.parse(s) as Record<string, unknown>)
      .find((m) => m.type === 'activity.update');
    expect(activityMsg?.active_view).toBe(window.location.pathname);

    // Window blur must NOT cancel an active toggle-talk turn
    window.dispatchEvent(new Event('blur'));
    expect(controller.getState().micState).toBe('sending');

    // Second toggle commits and releases the mic
    await controller.toggleTalk();
    expect(controller.getState().micState).toBe('mic_off');
    expect(audio.streamsCreated[0].tracks[0].stop).toHaveBeenCalledTimes(1);
    const endMsg = sockets[0].sent
      .filter((m): m is string => typeof m === 'string')
      .map((s) => JSON.parse(s) as Record<string, unknown>)
      .find((m) => m.type === 'input.end');
    expect(endMsg?.disposition).toBe('commit');
    expect(endMsg?.reason).toBe('stop');

    controller.destroyForTests();
    resetVoiceEventsStateForTests();
  });

  it('stops capture & local listening without auto-restart on mode change, 4404 close, and runtime Hub disable', async () => {
    resetServerFlagStateForTests();
    setServerFlags({ [VOICE_MODE_FLAG]: true });
    setVoicePreferences({ mode: 'toggle_talk' });

    const { controller, audio, sockets } = createHarness();
    await controller.toggleTalk();
    controller.setLocalListening(true);
    expect(controller.getState().micState).toBe('sending');
    expect(controller.getState().localListening).toBe(true);

    // 1. Mode change stops capture & local listening, discards input, never auto-restarts
    setVoicePreferences({ mode: 'push_to_talk' });
    expect(controller.getState().micState).toBe('mic_off');
    expect(controller.getState().localListening).toBe(false);
    expect(audio.streamsCreated[0].tracks[0].stop).toHaveBeenCalledTimes(1);
    expect(audio.streamsCreated).toHaveLength(1);

    // 2. Runtime Hub disable via setServerFlags -> VOICE_EXPERIMENT_CHANGED_EVENT
    await controller.beginPushToTalk();
    controller.setLocalListening(true);
    expect(controller.getState().micState).toBe('sending');

    setServerFlags({ [VOICE_MODE_FLAG]: false });
    expect(controller.getState().micState).toBe('mic_off');
    expect(controller.getState().localListening).toBe(false);
    expect(controller.getState().connectionState).toBe('disconnected');
    expect(audio.streamsCreated[1].tracks[0].stop).toHaveBeenCalledTimes(1);

    // 3. Direct VOICE_EXPERIMENT_CHANGED_EVENT and 4404 WS close
    setServerFlags({ [VOICE_MODE_FLAG]: true });
    await controller.beginPushToTalk();
    sockets.at(-1)!.close(4404, 'experiment_disabled');
    expect(controller.getState().micState).toBe('mic_off');
    expect(controller.getState().error?.recoverable).toBe(false);

    publishVoiceExperimentChanged(false);
    expect(controller.getState().micState).toBe('mic_off');

    controller.destroyForTests();
    resetVoiceEventsStateForTests();
    resetServerFlagStateForTests();
  });

  it('returns null from getEffectiveVoiceMode for unavailable saved mode, blocks capture, and never opens mic when capability is restored', async () => {
    resetVoiceEventsStateForTests();
    // Absent preferences default to push_to_talk
    expect(getEffectiveVoiceMode()).toBe('push_to_talk');

    // Stored hotword mode when hotwordAvailable is false -> null, preserves saved choice & phrases
    setVoicePreferences({ mode: 'hotword', hotwordPhrases: ['hey scion'] });
    expect(getVoicePreferences().mode).toBe('hotword');
    expect(getVoicePreferences().hotwordPhrases).toEqual(['hey scion']);
    expect(getEffectiveVoiceMode()).toBeNull();

    const { controller, audio } = createHarness();
    await controller.beginPushToTalk();
    await controller.toggleTalk();
    expect(audio.streamsCreated).toHaveLength(0);
    expect(controller.getState().micState).toBe('mic_off');

    // Saved toggle_talk when toggleTalkAvailable is false -> null, blocks activation
    setVoicePreferences({ mode: 'toggle_talk' });
    setVoiceCapabilities({ toggleTalkAvailable: false });
    expect(getEffectiveVoiceMode()).toBeNull();
    await controller.toggleTalk();
    expect(audio.streamsCreated).toHaveLength(0);

    // Restoring capabilities updates availability without opening the mic
    setVoiceCapabilities({ hotwordAvailable: true, toggleTalkAvailable: true });
    expect(getEffectiveVoiceMode()).toBe('toggle_talk');
    expect(audio.streamsCreated).toHaveLength(0);
    expect(controller.getState().micState).toBe('mic_off');

    setVoicePreferences({ mode: 'hotword' });
    expect(getEffectiveVoiceMode()).toBe('hotword');
    expect(audio.streamsCreated).toHaveLength(0);

    controller.destroyForTests();
    resetVoiceEventsStateForTests();
  });

  it('keeps acquiringMic locked for activation #2 when cancelled activation #1 getUserMedia resolves or rejects late', async () => {
    // Case A: activation #1 resolves late while activation #2 is still acquiring
    {
      const { controller, audio } = createHarness();
      const resolvers: Array<(s: MediaStream) => void> = [];
      let acquireCount = 0;
      audio.acquireImpl = () => {
        acquireCount++;
        return new Promise<MediaStream>((resolve) => {
          resolvers.push(resolve);
        });
      };

      const p1 = controller.beginPushToTalk();
      expect(acquireCount).toBe(1);

      // Cancel #1 while getUserMedia is pending, then start #2
      controller.endPushToTalk('cancel', 'discard');
      const p2 = controller.beginPushToTalk();
      expect(acquireCount).toBe(2);

      // Activation #1 settles late -> stale stream stopped, acquiringMic stays true for #2
      const staleStream1 = new FakeMediaStream(1);
      resolvers[0](staleStream1 as unknown as MediaStream);
      await p1;
      expect(staleStream1.tracks[0].stop).toHaveBeenCalledTimes(1);

      // Activation #3 must be blocked because #2 is still acquiring
      const p3 = controller.beginPushToTalk();
      expect(acquireCount).toBe(2);
      await p3;

      // Activation #2 resolves and completes cleanly
      const activeStream2 = new FakeMediaStream(1);
      resolvers[1](activeStream2 as unknown as MediaStream);
      await p2;
      expect(controller.getState().micState).toBe('sending');
      expect(activeStream2.tracks[0].stop).not.toHaveBeenCalled();

      controller.endPushToTalk('release', 'commit');
      expect(activeStream2.tracks[0].stop).toHaveBeenCalledTimes(1);
      controller.destroyForTests();
    }

    // Case B: activation #1 rejects late while activation #2 is still acquiring
    {
      const { controller, audio } = createHarness();
      const settled: Array<{
        resolve: (s: MediaStream) => void;
        reject: (err: unknown) => void;
      }> = [];
      let acquireCount = 0;
      audio.acquireImpl = () => {
        acquireCount++;
        return new Promise<MediaStream>((resolve, reject) => {
          settled.push({ resolve, reject });
        });
      };

      const p1 = controller.beginPushToTalk();
      controller.endPushToTalk('cancel', 'discard');
      const p2 = controller.beginPushToTalk();
      expect(acquireCount).toBe(2);

      // Activation #1 rejects late -> must NOT clear acquiringMic held by #2
      settled[0].reject(new VoiceAudioError('permission_denied', 'late denial'));
      await p1;
      expect(controller.getState().error).toBeNull();

      // Activation #3 is still blocked while #2 is pending
      const p3 = controller.beginPushToTalk();
      expect(acquireCount).toBe(2);
      await p3;

      // Activation #2 resolves cleanly
      const activeStream2 = new FakeMediaStream(1);
      settled[1].resolve(activeStream2 as unknown as MediaStream);
      await p2;
      expect(controller.getState().micState).toBe('sending');

      controller.endPushToTalk('release', 'commit');
      controller.destroyForTests();
    }
    resetVoiceEventsStateForTests();
  });

  it('preserves pre-ready epoch 0 setup error through handleTransportClose and ready rejection without leaking raw server details', async () => {
    const audio = new FakeAudioEngine();
    const sockets: MockSocket[] = [];
    const controller = new VoiceController({
      audioEngine: audio,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: () => {
          const s = new MockSocket();
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      },
    });
    controllers.push(controller);

    // 1. Direct connect() path
    const connectPromise = controller.connect();
    sockets[0].onopen?.(new Event('open'));
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 0,
        code: 'provider_error',
        message: 'raw internal error: missing voice provider secret',
        recoverable: false,
      })
    );
    sockets[0].drop(1008, 'provider_error');
    await connectPromise;

    expect(controller.getState().error).toEqual({
      kind: 'transport',
      message:
        'Voice Mode is not configured on this server. Ask an administrator to configure a voice provider.',
      recoverable: false,
      providerUnconfigured: true,
    });
    expect(controller.getState().error?.message).not.toBe(
      'Voice connection closed by server policy.'
    );
    expect(controller.getState().error?.message).not.toContain('secret');

    // 2. Push-to-talk beginCapture() path
    const pttPromise = controller.beginPushToTalk();
    await vi.waitFor(() => {
      expect(sockets).toHaveLength(2);
    });
    sockets[1].onopen?.(new Event('open'));
    sockets[1].receive(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 0,
        code: 'provider_error',
        message: 'raw internal error: provider unconfigured',
        recoverable: false,
      })
    );
    sockets[1].drop(1008, 'provider_error');
    await pttPromise;

    expect(controller.getState().micState).toBe('mic_off');
    expect(controller.getState().error?.message).toBe(
      'Voice Mode is not configured on this server. Ask an administrator to configure a voice provider.'
    );
  });

  it('distinguishes stale/missing session from unconfigured provider, falls back on unknown 1008, and clears prior error on retry', async () => {
    const audio = new FakeAudioEngine();
    const sockets: MockSocket[] = [];
    const controller = new VoiceController({
      audioEngine: audio,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: () => {
          const s = new MockSocket();
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      },
    });
    controllers.push(controller);

    // Connect once to establish a session, then drop transport.
    const initial = controller.connect();
    sockets[0].completeHandshake(1, 'vs_old_session');
    await initial;
    sockets[0].drop(1006, '');

    // 1. Reconnect hits stale/missing session -> distinct safe message from unconfigured provider.
    const staleAttempt = controller.connect();
    sockets[1].onopen?.(new Event('open'));
    sockets[1].receive(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 0,
        code: 'session_not_found',
        message: 'session vs_old_session not found in hub registry',
        recoverable: false,
      })
    );
    sockets[1].drop(1008, 'session_not_found');
    await staleAttempt;

    const staleMessage = controller.getState().error?.message;
    expect(staleMessage).toBe(
      'Your previous voice session expired. Use the toolbar microphone to start a new session.'
    );
    expect(staleMessage).not.toBe(
      'Voice Mode is not configured on this server. Ask an administrator to configure a voice provider.'
    );
    expect(staleMessage).not.toContain('vs_old_session');
    expect(controller.getState().error?.recoverable).toBe(true);

    // 2. Retry clears prior error immediately before handshake settles.
    const observedErrors: Array<string | null> = [];
    const unsub = controller.subscribe((s) => observedErrors.push(s.error?.message ?? null));
    const retryPromise = controller.connect();
    expect(controller.getState().error).toBeNull();
    expect(observedErrors).toContain(null);

    // Generic unknown 1008 close still falls back safely to the generic policy message.
    sockets[2].onopen?.(new Event('open'));
    sockets[2].drop(1008, 'unknown_server_reason');
    await retryPromise;
    expect(controller.getState().error).toEqual({
      kind: 'transport',
      message: 'Voice connection closed by server policy.',
      recoverable: false,
    });

    // 3. Subsequent retry clears error on beginPushToTalk() and succeeds cleanly.
    const recoverPromise = controller.beginPushToTalk();
    await vi.waitFor(() => {
      expect(sockets).toHaveLength(4);
    });
    expect(controller.getState().error).toBeNull();
    sockets[3].completeHandshake(1, 'vs_new_session');
    await recoverPromise;
    expect(controller.getState().error).toBeNull();
    expect(controller.getState().micState).toBe('sending');

    unsub();
    controller.endPushToTalk('release', 'commit');
    resetVoiceEventsStateForTests();
  });

  it('distinguishes post-ready planning vs post-acceptance speech failure and gates "already sent" strictly on matching committed receipts', async () => {
    const audio = new FakeAudioEngine();
    const sockets: MockSocket[] = [];
    const controller = new VoiceController({
      audioEngine: audio,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: () => {
          const s = new MockSocket();
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      },
    });
    controllers.push(controller);

    const connectPromise = controller.connect();
    sockets[0].completeHandshake(1, 'vs_stage_diag');
    await connectPromise;

    // 1. Planning failure: safe guidance, zero raw server text, NEVER says "already sent".
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 1,
        code: 'provider_error',
        stage: 'planning',
        request_id: 'req-plan-fail',
        message: 'raw gemini error: sk-secret-token transcript="deploy now"',
        recoverable: true,
      })
    );
    const planningError = controller.getState().error?.message ?? '';
    expect(planningError).toContain("Couldn't process your voice request");
    expect(planningError.toLowerCase()).not.toContain('already sent');
    expect(planningError).not.toContain('sk-secret-token');
    expect(planningError).not.toContain('deploy now');

    // 2. Post-acceptance speech failure with matching committed receipt -> scoped to receipt warning WITH "already sent".
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req-accepted-1',
        outcome: 'accepted',
        message_id: 'msg-committed-1',
        recipient: 'build-agent',
        project: 'alpha',
      })
    );
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 1,
        code: 'provider_error',
        stage: 'speech_synthesis',
        request_id: 'req-accepted-1',
        message: 'raw tts error: sk-secret-token pcm=DEADBEEF',
        recoverable: true,
      })
    );
    const speechAcceptedWarning = controller.getState().receiptWarnings['req-accepted-1'];
    expect(speechAcceptedWarning).toBeDefined();
    expect(speechAcceptedWarning.committed).toBe(true);
    expect(speechAcceptedWarning.message).not.toBe(planningError);
    expect(speechAcceptedWarning.message.toLowerCase()).toContain('already sent');
    expect(speechAcceptedWarning.message).not.toContain('sk-secret-token');
    expect(speechAcceptedWarning.message).not.toContain('DEADBEEF');

    // 3. Planning failure AFTER an earlier accepted turn must STILL never say "already sent".
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 1,
        code: 'provider_error',
        stage: 'planning',
        request_id: 'req-accepted-1',
        message: 'raw planning failure',
        recoverable: true,
      })
    );
    expect((controller.getState().error?.message ?? '').toLowerCase()).not.toContain(
      'already sent'
    );

    // 4. Speech failure for non-committed outcomes (denied, ambiguous, unknown) must NEVER say "already sent".
    for (const outcome of ['denied', 'ambiguous', 'unknown'] as const) {
      const reqId = `req-${outcome}`;
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'tool.result',
          epoch: 1,
          request_id: reqId,
          outcome,
          ...(outcome === 'ambiguous'
            ? {
                candidates: [
                  { agent_id: 'a', project: 'p1' },
                  { agent_id: 'b', project: 'p2' },
                ],
              }
            : {}),
        })
      );
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'session.error',
          epoch: 1,
          code: 'provider_error',
          stage: 'speech_synthesis',
          request_id: reqId,
          message: 'speech synthesis failed',
          recoverable: true,
        })
      );
      const scopedWarning = controller.getState().receiptWarnings[reqId];
      expect(scopedWarning).toBeDefined();
      expect(scopedWarning.committed).toBe(false);
      expect(scopedWarning.message.toLowerCase()).not.toContain('already sent');
    }

    // 5. Speech failure with unmatched request_id or omitted request_id must NEVER say "already sent".
    for (const reqId of ['req-unmatched-turn', undefined]) {
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'session.error',
          epoch: 1,
          code: 'provider_error',
          stage: 'speech_synthesis',
          ...(reqId ? { request_id: reqId } : {}),
          message: 'speech synthesis failed',
          recoverable: true,
        })
      );
      expect((controller.getState().error?.message ?? '').toLowerCase()).not.toContain(
        'already sent'
      );
    }

    resetVoiceEventsStateForTests();
  });

  it('transitions playing replyCards out of playing on transport loss while preserving text and attribution and preventing false completion', async () => {
    const { controller, audio, sockets } = createHarness();
    await controller.connect();

    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_playing',
        sender: 'build-agent',
        project: 'scion',
        summary: 'Build succeeded with 3 warnings.',
        link: '/chat/dm/build-agent',
        arrival_seq: 1,
        playback_state: 'playing',
      })
    );
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_pending',
        sender: 'qa-agent',
        project: 'scion',
        summary: 'Smoke tests queued.',
        arrival_seq: 2,
        playback_state: 'pending',
      })
    );
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_1',
        stream_id: 1,
        generation: 1,
        message_ids: ['msg_playing'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        total_frames: 2,
        start_seq: 0,
      })
    );
    for (let seq = 0; seq < 2; seq++) {
      sockets[0].receive(
        encodeAudioFrame({
          version: 1,
          kind: FrameKind.Playback,
          flags: 0,
          streamId: 1,
          epoch: 1,
          generation: 1,
          sequence: seq,
          payload: new Uint8Array(960),
        })
      );
    }
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'playback.end',
        epoch: 1,
        playback_id: 'pb_1',
        generation: 1,
        reason: 'generated',
        last_sent_seq: 1,
      })
    );

    // Mid-playback: frame 0 rendered, frame 1 not yet rendered
    audio.renderedCallback?.(1, 0);
    expect(controller.getState().playbackActive).toBe(true);

    // Transport drops mid-playback
    sockets[0].drop(1006, 'network_drop');

    const afterDrop = controller.getState();
    expect(afterDrop.connectionState).toBe('disconnected');
    expect(afterDrop.playbackActive).toBe(false);
    expect(afterDrop.error?.kind).toBe('transport');
    expect(afterDrop.error?.message).toContain('Voice connection lost');
    expect(audio.flushedMinGenerations).toContain(2);

    // No reply card may remain stuck in 'playing'; text and attribution stay intact
    expect(afterDrop.replyCards.some((c) => c.playback_state === 'playing')).toBe(false);
    const interruptedCard = afterDrop.replyCards.find((c) => c.message_id === 'msg_playing');
    expect(interruptedCard).toEqual(
      expect.objectContaining({
        message_id: 'msg_playing',
        sender: 'build-agent',
        project: 'scion',
        summary: 'Build succeeded with 3 warnings.',
        link: '/chat/dm/build-agent',
        arrival_seq: 1,
        playback_state: 'interrupted',
      })
    );
    const pendingCard = afterDrop.replyCards.find((c) => c.message_id === 'msg_pending');
    expect(pendingCard?.playback_state).toBe('pending');

    // A late worklet render callback after transport loss must NOT mark playback completed
    audio.renderedCallback?.(1, 1);
    const sentAfterDrop = sockets[0].sent
      .filter((m): m is string => typeof m === 'string')
      .map((s) => JSON.parse(s) as { type: string; status?: string });
    expect(sentAfterDrop.some((m) => m.type === 'playback.ack' && m.status === 'completed')).toBe(
      false
    );
    expect(sockets).toHaveLength(1);
  });

  it('supports safe explicit replay after reconnect without automatic send or false completion before playback ack', async () => {
    const audio = new FakeAudioEngine();
    const sockets: MockSocket[] = [];
    const controller = new VoiceController({
      audioEngine: audio,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: () => {
          const s = new MockSocket();
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      },
    });
    controllers.push(controller);

    const p1 = controller.connect();
    sockets[0].completeHandshake(1, 'vs_replay_1');
    await p1;

    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_replay_1',
        sender: 'build-agent',
        project: 'scion',
        summary: 'Deployment ready for review.',
        arrival_seq: 1,
        playback_state: 'playing',
      })
    );
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_1',
        stream_id: 1,
        generation: 1,
        message_ids: ['msg_replay_1'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        total_frames: 2,
        start_seq: 0,
      })
    );
    for (let seq = 0; seq < 2; seq++) {
      sockets[0].receive(
        encodeAudioFrame({
          version: 1,
          kind: FrameKind.Playback,
          flags: 0,
          streamId: 1,
          epoch: 1,
          generation: 1,
          sequence: seq,
          payload: new Uint8Array(960),
        })
      );
    }
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'playback.end',
        epoch: 1,
        playback_id: 'pb_1',
        generation: 1,
        reason: 'generated',
        last_sent_seq: 1,
      })
    );
    audio.renderedCallback?.(1, 0);

    // Drop transport mid-playback
    sockets[0].drop(1006, 'network_drop');
    // Late worklet callback must not poison completed_ids
    audio.renderedCallback?.(1, 1);

    // Selecting or dismissing while disconnected must not auto-connect, send anything, or desync local cards
    controller.selectCard('msg_replay_1');
    void controller.dismissCard('msg_replay_1');
    expect(sockets).toHaveLength(1);
    expect(controller.getState().replyCards).toHaveLength(1);

    // Explicit reconnect
    const p2 = controller.connect();
    sockets[1].completeHandshake(2, 'vs_replay_1');
    await p2;

    const sock2Msgs = () =>
      sockets[1].sent
        .filter((m): m is string => typeof m === 'string')
        .map((s) => JSON.parse(s) as Record<string, unknown>);

    // Verify session.hello cursor reports incomplete pb_1 (never in completed_ids)
    const hello = sock2Msgs().find((m) => m.type === 'session.hello');
    expect(hello).toBeDefined();
    const cursor = hello!.cursor as Record<string, unknown>;
    expect(cursor.playback_id).toBe('pb_1');
    expect(cursor.last_acked_seq).toBe(0);
    expect(cursor.completed_ids).toBeUndefined();

    // Zero automatic send on reconnect (no card.action, no input.start, no playback.ack)
    expect(sock2Msgs().map((m) => m.type)).toEqual(['session.hello']);
    expect(sockets[1].sent.filter((m) => m instanceof ArrayBuffer)).toHaveLength(0);

    // Hub reconciles pending card on reconnect
    sockets[1].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 2,
        message_id: 'msg_replay_1',
        sender: 'build-agent',
        project: 'scion',
        summary: 'Deployment ready for review.',
        arrival_seq: 1,
        playback_state: 'pending',
      })
    );
    expect(controller.getState().replyCards[0].playback_state).toBe('pending');

    // User explicitly triggers replay
    controller.selectCard('msg_replay_1');
    const selectedActions = sock2Msgs().filter(
      (m) => m.type === 'card.action' && m.action === 'selected' && m.message_id === 'msg_replay_1'
    );
    expect(selectedActions).toHaveLength(1);
    expect(sock2Msgs().some((m) => m.type === 'input.start')).toBe(false);
    expect(sock2Msgs().some((m) => m.type === 'playback.ack' && m.status === 'completed')).toBe(
      false
    );

    // Hub streams replay at generation 2
    sockets[1].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 2,
        message_id: 'msg_replay_1',
        sender: 'build-agent',
        project: 'scion',
        summary: 'Deployment ready for review.',
        arrival_seq: 1,
        playback_state: 'playing',
      })
    );
    sockets[1].receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 2,
        playback_id: 'pb_2',
        stream_id: 2,
        generation: 2,
        message_ids: ['msg_replay_1'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        total_frames: 2,
        start_seq: 0,
      })
    );
    for (let seq = 0; seq < 2; seq++) {
      sockets[1].receive(
        encodeAudioFrame({
          version: 1,
          kind: FrameKind.Playback,
          flags: 0,
          streamId: 2,
          epoch: 2,
          generation: 2,
          sequence: seq,
          payload: new Uint8Array(960),
        })
      );
    }
    sockets[1].receive(
      JSON.stringify({
        v: 1,
        type: 'playback.end',
        epoch: 2,
        playback_id: 'pb_2',
        generation: 2,
        reason: 'generated',
        last_sent_seq: 1,
      })
    );

    // Before final frame renders: still active, zero completed ack
    audio.renderedCallback?.(2, 0);
    expect(controller.getState().playbackActive).toBe(true);
    expect(sock2Msgs().some((m) => m.type === 'playback.ack' && m.status === 'completed')).toBe(
      false
    );

    // Final frame renders -> completed ack sent for pb_2
    audio.renderedCallback?.(2, 1);
    expect(controller.getState().playbackActive).toBe(false);
    const completedAck = sock2Msgs().find(
      (m) => m.type === 'playback.ack' && m.status === 'completed'
    );
    expect(completedAck).toEqual(
      expect.objectContaining({
        playback_id: 'pb_2',
        generation: 2,
        seq: 1,
        status: 'completed',
      })
    );
  });

  it('queues a delayed reply silently during toggle capture without interrupting capture and plays it after turn completion', async () => {
    setVoicePreferences({ mode: 'toggle_talk' });
    const { controller, audio, sockets } = createHarness();

    await controller.toggleTalk();
    expect(controller.getState().micState).toBe('sending');
    expect(controller.getState().activeTrigger).toBe('toggle');

    // Emit initial capture audio frame
    audio.emitPcm?.(new Uint8Array(960));
    expect(sockets[0].sent.filter((m) => m instanceof ArrayBuffer)).toHaveLength(1);

    // Delayed reply arrives while toggle capture is active
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_delayed',
        sender: 'ci-agent',
        project: 'scion',
        summary: 'CI pipeline passed.',
        arrival_seq: 1,
        playback_state: 'pending',
      })
    );

    // Reply is queued silently; capture continues uninterrupted with zero playback audio
    expect(controller.getState().micState).toBe('sending');
    expect(controller.getState().activeTrigger).toBe('toggle');
    expect(controller.getState().playbackActive).toBe(false);
    expect(audio.enqueuedFrames).toHaveLength(0);
    expect(audio.streamsCreated[0].tracks[0].stop).not.toHaveBeenCalled();
    expect(controller.getState().replyCards).toEqual([
      expect.objectContaining({
        message_id: 'msg_delayed',
        sender: 'ci-agent',
        project: 'scion',
        summary: 'CI pipeline passed.',
        playback_state: 'pending',
      }),
    ]);

    // Capture continues sending audio frames after delayed reply arrival
    audio.emitPcm?.(new Uint8Array(960));
    expect(sockets[0].sent.filter((m) => m instanceof ArrayBuffer)).toHaveLength(2);

    // Complete toggle turn
    await controller.toggleTalk();
    expect(controller.getState().micState).toBe('mic_off');
    expect(audio.streamsCreated[0].tracks[0].stop).toHaveBeenCalledTimes(1);
    expect(controller.getState().replyCards).toHaveLength(1);

    // Hub now plays the queued delayed reply after turn completion
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_delayed',
        sender: 'ci-agent',
        project: 'scion',
        summary: 'CI pipeline passed.',
        arrival_seq: 1,
        playback_state: 'playing',
      })
    );
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_delayed',
        stream_id: 1,
        generation: 1,
        message_ids: ['msg_delayed'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        total_frames: 2,
        start_seq: 0,
      })
    );
    for (let seq = 0; seq < 2; seq++) {
      sockets[0].receive(
        encodeAudioFrame({
          version: 1,
          kind: FrameKind.Playback,
          flags: 0,
          streamId: 1,
          epoch: 1,
          generation: 1,
          sequence: seq,
          payload: new Uint8Array(960),
        })
      );
    }
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'playback.end',
        epoch: 1,
        playback_id: 'pb_delayed',
        generation: 1,
        reason: 'generated',
        last_sent_seq: 1,
      })
    );

    expect(controller.getState().playbackActive).toBe(true);
    expect(controller.getState().replyCards[0].playback_state).toBe('playing');
    expect(audio.enqueuedFrames).toHaveLength(2);

    audio.renderedCallback?.(1, 0);
    audio.renderedCallback?.(1, 1);
    expect(controller.getState().playbackActive).toBe(false);
    const ackMsgs = sockets[0].sent
      .filter((m): m is string => typeof m === 'string')
      .map((s) => JSON.parse(s) as { type: string; playback_id?: string; status?: string })
      .filter((m) => m.type === 'playback.ack' && m.status === 'completed');
    expect(ackMsgs).toHaveLength(1);
    expect(ackMsgs[0].playback_id).toBe('pb_delayed');

    resetVoiceEventsStateForTests();
  });

  it('preserves receipt and shows receipt-check guidance when idle timeout interrupts an in-flight turn after acceptance', async () => {
    const audio = new FakeAudioEngine();
    const sockets: MockSocket[] = [];
    const controller = new VoiceController({
      audioEngine: audio,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: () => {
          const s = new MockSocket();
          sockets.push(s);
          return s as unknown as WebSocket;
        },
      },
    });
    controllers.push(controller);

    const connectPromise = controller.connect();
    sockets[0].completeHandshake(1, 'vs_idle_receipt');
    await connectPromise;

    // Server emits tool.result(accepted) before idle timeout interrupts receipt playback synthesis.
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'tool.result',
        epoch: 1,
        request_id: 'req_idle_1',
        utterance_id: 'utt_idle_1',
        outcome: 'accepted',
        message_id: 'msg_idle_1',
        recipient: 'agent-alpha',
        project: 'demo',
      })
    );
    sockets[0].receive(
      JSON.stringify({
        v: 1,
        type: 'session.close',
        epoch: 1,
        code: 'idle_timeout',
        reason: 'idle_timeout_in_flight_turn',
      })
    );
    sockets[0].drop(1000, 'idle_timeout_in_flight_turn');

    const state = controller.getState();
    expect(state.connectionState).toBe('disconnected');
    expect(state.receipts).toHaveLength(1);
    expect(state.receipts[0]).toMatchObject({
      request_id: 'req_idle_1',
      outcome: 'accepted',
      message_id: 'msg_idle_1',
    });
    expect(state.error).toMatchObject({
      kind: 'transport',
      recoverable: true,
    });
    expect(state.error?.message).toMatch(/receipt/i);
    expect(state.error?.message).not.toMatch(/\b(sent|unsent|reconnect)\b/i);
    // Zero automatic reconnect or resend.
    expect(sockets).toHaveLength(1);
    resetVoiceEventsStateForTests();
  });
  describe('mid-speech underrun counter', () => {
    const FRAMES = 6;

    async function startReply(kind: 'reply' | 'cue' = 'reply') {
      const h = createHarness();
      const p = h.controller.connect();
      await vi.waitFor(() => expect(h.sockets).toHaveLength(1));
      h.sockets[0].completeHandshake(1, 'vs_underrun');
      await p;
      const send = (obj: Record<string, unknown>) =>
        h.sockets[0].receive(JSON.stringify({ v: 1, epoch: 1, ...obj }));
      send({
        type: 'playback.start',
        playback_id: 'pb_u',
        stream_id: 1,
        generation: 1,
        message_ids: ['msg_u'],
        kind,
        audio: defaultAudioFormat(),
        total_frames: FRAMES,
        start_seq: 0,
      });
      for (let seq = 0; seq < FRAMES; seq++) {
        h.sockets[0].receive(
          encodeAudioFrame({
            version: 1,
            kind: FrameKind.Playback,
            flags: 0,
            streamId: 1,
            epoch: 1,
            generation: 1,
            sequence: seq,
            payload: new Uint8Array(960),
          })
        );
      }
      return { ...h, send };
    }

    it('counts a delayed refill that starves the queue before playback.end', async () => {
      const { controller, audio } = await startReply();
      for (let seq = 0; seq < 3; seq++) audio.renderedCallback?.(1, seq);
      audio.underrunListener?.();
      expect(controller.midSpeechUnderrunCount).toBe(1);
      audio.underrunListener?.();
      expect(controller.midSpeechUnderrunCount).toBe(2);
    });

    it('records measured gap total/max, min queue depth and worklet drops (no cause labels)', async () => {
      const { controller, audio, send } = await startReply();
      audio.renderedCallback?.(1, 0, 40);
      audio.renderedCallback?.(1, 1, 12);
      audio.renderedCallback?.(1, 2, 30);
      audio.underrunListener?.(1);
      audio.gapListener?.(120, 1);
      audio.underrunListener?.(1);
      audio.gapListener?.(300, 1);
      audio.queueDropListener?.(3);
      // A gap that closes without a counted underrun is ignored.
      audio.gapListener?.(999, 1);
      const m = controller.playbackMetricsSnapshot();
      expect(m).toMatchObject({
        gapCount: 2,
        gapTotalMs: 420,
        gapMaxMs: 300,
        minQueueDepthFrames: 12,
        workletQueueDrops: 3,
        negotiatedWindow: expect.any(Number),
        ackBatchSize: expect.any(Number),
      });
      expect(Object.keys(m).sort()).toEqual(
        [
          'ackBatchSize',
          'gapCount',
          'gapMaxMs',
          'gapTotalMs',
          'minQueueDepthFrames',
          'negotiatedWindow',
          'renderedNonzeroPcmFrames',
          'renderedPcmFrames',
          'workletQueueDrops',
        ].sort()
      );
      // Tail drain after end-of-stream must not lower the min depth.
      send({
        type: 'playback.end',
        playback_id: 'pb_u',
        generation: 1,
        reason: 'generated',
        last_sent_seq: FRAMES - 1,
      });
      audio.renderedCallback?.(1, 3, 0);
      expect(controller.playbackMetricsSnapshot().minQueueDepthFrames).toBe(12);
    });

    it('a stale-generation gap does not clear the open gap before the matching gap lands', async () => {
      const { controller, audio } = await startReply();
      audio.renderedCallback?.(1, 0, 20);
      audio.underrunListener?.(1);
      audio.gapListener?.(500, 99); // stale/out-of-order gap from another generation
      expect(controller.playbackMetricsSnapshot().gapTotalMs).toBe(0);
      audio.gapListener?.(150, 1); // the real gap for the counted underrun
      expect(controller.playbackMetricsSnapshot()).toMatchObject({
        gapCount: 1,
        gapTotalMs: 150,
        gapMaxMs: 150,
      });
    });

    it('does not count a normal end after every frame rendered', async () => {
      const { controller, audio, send } = await startReply();
      send({
        type: 'playback.end',
        playback_id: 'pb_u',
        generation: 1,
        reason: 'generated',
        last_sent_seq: FRAMES - 1,
      });
      for (let seq = 0; seq < FRAMES; seq++) audio.renderedCallback?.(1, seq);
      audio.underrunListener?.();
      expect(controller.midSpeechUnderrunCount).toBe(0);
    });

    it('counts starvation after playback.end while sent frames are still unrendered', async () => {
      const { controller, audio, send } = await startReply();
      send({
        type: 'playback.end',
        playback_id: 'pb_u',
        generation: 1,
        reason: 'generated',
        last_sent_seq: FRAMES - 1,
      });
      audio.renderedCallback?.(1, 0);
      audio.underrunListener?.();
      expect(controller.midSpeechUnderrunCount).toBe(1);
    });

    it('does not count after an interrupted playback.end or when nothing is playing', async () => {
      const { controller, audio, send } = await startReply();
      audio.underrunListener?.();
      expect(controller.midSpeechUnderrunCount).toBe(1);
      send({
        type: 'playback.end',
        playback_id: 'pb_u',
        generation: 1,
        reason: 'interrupted',
        last_sent_seq: 2,
      });
      audio.underrunListener?.();
      expect(controller.midSpeechUnderrunCount).toBe(1);
    });

    it('ignores a gen1 underrun that lands after gen2 playback.start', async () => {
      const { controller, audio, send } = await startReply('cue');
      send({
        type: 'playback.end',
        playback_id: 'pb_u',
        generation: 1,
        reason: 'generated',
        last_sent_seq: FRAMES - 1,
      });
      for (let seq = 0; seq < FRAMES; seq++) audio.renderedCallback?.(1, seq);
      send({
        type: 'playback.start',
        playback_id: 'pb_2',
        stream_id: 1,
        generation: 2,
        message_ids: ['m2'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        total_frames: 4,
        start_seq: 0,
      });
      audio.underrunListener?.(1);
      expect(controller.midSpeechUnderrunCount).toBe(0);
      audio.underrunListener?.(2);
      expect(controller.midSpeechUnderrunCount).toBe(1);
    });

    it('does not count before any playback has started', async () => {
      const h = createHarness();
      const p = h.controller.connect();
      await vi.waitFor(() => expect(h.sockets).toHaveLength(1));
      h.sockets[0].completeHandshake(1, 'vs_idle');
      await p;
      h.audio.underrunListener?.();
      expect(h.controller.midSpeechUnderrunCount).toBe(0);
    });

    describe('cue followed by reply (generation transition)', () => {
      async function connectCueHarness() {
        const h = createHarness();
        const p = h.controller.connect();
        await vi.waitFor(() => expect(h.sockets).toHaveLength(1));
        h.sockets[0].completeHandshake(1, 'vs_cue');
        await p;
        const send = (obj: Record<string, unknown>) =>
          h.sockets[0].receive(JSON.stringify({ v: 1, epoch: 1, ...obj }));
        const start = (id: string, generation: number, kind: string) =>
          send({
            type: 'playback.start',
            playback_id: id,
            stream_id: 1,
            generation,
            message_ids: ['m_' + id],
            kind,
            audio: defaultAudioFormat(),
            total_frames: 1,
            start_seq: 0,
          });
        const frame = (generation: number, sequence: number) =>
          h.sockets[0].receive(
            encodeAudioFrame({
              version: 1,
              kind: FrameKind.Playback,
              flags: 0,
              streamId: 1,
              epoch: 1,
              generation,
              sequence,
              payload: new Uint8Array(960),
            })
          );
        const end = (id: string, generation: number, reason = 'generated') =>
          send({
            type: 'playback.end',
            playback_id: id,
            generation,
            reason,
            last_sent_seq: 0,
          });
        return { ...h, start, frame, end };
      }

      it('keeps an ended cue draining when the reply playback.start lands before the worklet consumed it', async () => {
        const { audio, start, frame, end } = await connectCueHarness();
        start('pb_cue', 1, 'cue');
        frame(1, 0);
        end('pb_cue', 1);
        start('pb_reply', 2, 'reply');
        frame(2, 0);
        expect(audio.enqueuedFrames).toEqual([
          { generation: 1, seq: 0 },
          { generation: 2, seq: 0 },
        ]);
        expect(audio.flushedMinGenerations).toEqual([1]);
      });

      it('still flushes when a non-cue playback is superseded by a higher generation', async () => {
        const { audio, start, frame } = await connectCueHarness();
        start('pb_a', 1, 'reply');
        frame(1, 0);
        start('pb_b', 2, 'reply');
        expect(audio.flushedMinGenerations).toEqual([1, 2]);
      });

      it('still flushes when a cue was interrupted instead of ending normally', async () => {
        const { audio, start, end } = await connectCueHarness();
        start('pb_cue', 1, 'cue');
        end('pb_cue', 1, 'interrupted');
        const afterEnd = audio.flushedMinGenerations.length;
        start('pb_reply', 2, 'reply');
        expect(audio.flushedMinGenerations.length).toBeGreaterThan(afterEnd);
      });

      it('drops a genuinely stale frame after the reply start', async () => {
        const { audio, start, frame, end } = await connectCueHarness();
        start('pb_cue', 1, 'cue');
        end('pb_cue', 1);
        start('pb_reply', 2, 'reply');
        frame(1, 0);
        expect(audio.enqueuedFrames).toEqual([]);
      });

      it('does not count the cue-to-reply transition as a mid-speech underrun', async () => {
        const { controller, audio, start, frame, end } = await connectCueHarness();
        start('pb_cue', 1, 'cue');
        frame(1, 0);
        end('pb_cue', 1);
        audio.renderedCallback?.(1, 0);
        start('pb_reply', 2, 'reply');
        audio.underrunListener?.(1);
        expect(controller.midSpeechUnderrunCount).toBe(0);
        expect(controller.getState().midSpeechUnderruns).toBe(0);
      });

      it('delayed audio init: cue frame enqueued before init completes is not flushed by the reply start', async () => {
        const { audio, start, frame, end } = await connectCueHarness();
        // Engine whose context is still initialising: frames resolve later.
        let release: () => void = () => undefined;
        const gate = new Promise<void>((r) => (release = r));
        const orig = audio.enqueuePlaybackFrame.bind(audio);
        audio.enqueuePlaybackFrame = async (...args: Parameters<typeof orig>) => {
          await gate;
          return orig(...args);
        };
        start('pb_cue', 1, 'cue');
        frame(1, 0);
        end('pb_cue', 1);
        start('pb_reply', 2, 'reply');
        frame(2, 0);
        expect(audio.flushedMinGenerations).toEqual([1]);
        release();
        await vi.waitFor(() => expect(audio.enqueuedFrames).toHaveLength(2));
        expect(audio.enqueuedFrames.map((f) => f.generation)).toEqual([1, 2]);
      });

      it('immediate interruption still flushes after a cue', async () => {
        const { audio, start, end } = await connectCueHarness();
        start('pb_cue', 1, 'cue');
        end('pb_cue', 1);
        start('pb_reply', 2, 'reply');
        end('pb_reply', 2, 'interrupted');
        expect(audio.flushedMinGenerations).toEqual([1, 3]);
      });
    });
  });

  describe('app.readiness renewal', () => {
    function createReadinessHarness(granted: string[], epoch = 3) {
      const audio = new FakeAudioEngine();
      const sockets: MockSocket[] = [];
      const controller = new VoiceController({
        audioEngine: audio,
        wsOptions: {
          url: 'ws://localhost:8080/api/v1/voice/ws',
          wsFactory: (_url, protocols) => {
            const sock = new MockSocket() as MockSocket & { protocol: string };
            sock.protocol = 'scion.voice.v1.ext';
            sock.protocols = [...protocols];
            sockets.push(sock);
            queueMicrotask(() => sock.completeHandshake(epoch, 'vs_ready_1', granted));
            return sock as unknown as WebSocket;
          },
        },
      });
      controllers.push(controller);
      return { controller, sockets, audio };
    }

    const frames = (sock: MockSocket, type: string) =>
      sock.sent
        .filter((m): m is string => typeof m === 'string')
        .map((m) => JSON.parse(m) as Record<string, unknown>)
        .filter((m) => m.type === type);

    const setVisibility = (state: 'visible' | 'hidden') => {
      Object.defineProperty(document, 'visibilityState', { value: state, configurable: true });
      document.dispatchEvent(new Event('visibilitychange'));
    };

    beforeEach(() => {
      vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
      Object.defineProperty(document, 'visibilityState', { value: 'visible', configurable: true });
    });

    afterEach(() => {
      vi.useRealTimers();
      Object.defineProperty(document, 'visibilityState', { value: 'visible', configurable: true });
    });

    it('sends immediately on ready, then every 5s, stamped with the current epoch', async () => {
      const { controller, sockets } = createReadinessHarness(['proactive', 'app_readiness_v1']);
      await controller.connect({ claimPlayback: true });
      expect(frames(sockets[0], 'app.readiness')).toEqual([
        {
          v: 1,
          type: 'app.readiness',
          epoch: 3,
          visible: true,
          audio_ready: true,
          mic_state: 'mic_off',
        },
      ]);
      vi.advanceTimersByTime(5000);
      vi.advanceTimersByTime(5000);
      expect(frames(sockets[0], 'app.readiness')).toHaveLength(3);
    });

    it('starts no mic and sends no activity.update while renewing', async () => {
      const { controller, sockets } = createReadinessHarness(['proactive', 'app_readiness_v1']);
      await controller.connect({ claimPlayback: true });
      vi.advanceTimersByTime(60000);
      expect(controller.getState().micState).toBe('mic_off');
      expect(frames(sockets[0], 'activity.update')).toHaveLength(0);
      expect(frames(sockets[0], 'input.start')).toHaveLength(0);
    });

    it('sends nothing when app_readiness_v1 is not granted', async () => {
      const { controller, sockets } = createReadinessHarness(['proactive']);
      await controller.connect({ claimPlayback: true });
      vi.advanceTimersByTime(30000);
      expect(frames(sockets[0], 'app.readiness')).toHaveLength(0);
      expect(
        (JSON.parse(sockets[0].sent[0] as string) as { capabilities: string[] }).capabilities
      ).toContain('app_readiness_v1');
    });

    it('sends nothing before audio is ready, and resumes once it is', async () => {
      const { controller, sockets } = createReadinessHarness(['proactive', 'app_readiness_v1']);
      await controller.connect();
      vi.advanceTimersByTime(15000);
      expect(frames(sockets[0], 'app.readiness')).toHaveLength(0);
      controller.claimPlayback();
      expect(frames(sockets[0], 'app.readiness')).toHaveLength(1);
    });

    it('claimPlayback() from an unarmed connected session sends activity.update(audio_ready: true) before positive app.readiness', async () => {
      const { controller, sockets } = createReadinessHarness([
        'proactive',
        'continuity',
        'app_readiness_v1',
      ]);
      await controller.connect();
      expect(frames(sockets[0], 'activity.update')).toHaveLength(0);
      expect(frames(sockets[0], 'app.readiness')).toHaveLength(0);

      controller.claimPlayback();

      const sent = sockets[0].sent
        .filter((m): m is string => typeof m === 'string')
        .map((m) => JSON.parse(m) as Record<string, unknown>);
      const activityIdx = sent.findIndex(
        (m) =>
          m.type === 'activity.update' &&
          m.presence === 'active' &&
          m.visible === true &&
          m.audio_ready === true
      );
      const readinessIdx = sent.findIndex(
        (m) =>
          m.type === 'app.readiness' &&
          m.visible === true &&
          m.audio_ready === true &&
          m.mic_state === 'mic_off'
      );
      const claimIdx = sent.findIndex((m) => m.type === 'playback.claim' && m.action === 'claim');

      expect(activityIdx).toBeGreaterThanOrEqual(0);
      expect(readinessIdx).toBeGreaterThan(activityIdx);
      expect(claimIdx).toBeGreaterThan(readinessIdx);
    });

    it('claimPlayback() sends no positive proof while hidden or while output is suspended', async () => {
      // Hidden tab: activity.update must carry visible:false/audio_ready:false and no positive app.readiness.
      const hidden = createReadinessHarness(['proactive', 'continuity', 'app_readiness_v1']);
      await hidden.controller.connect();
      setVisibility('hidden');
      const sentBeforeHiddenClaim = hidden.sockets[0].sent.length;
      hidden.controller.claimPlayback();
      vi.advanceTimersByTime(15000);

      const hiddenClaimFrames = hidden.sockets[0].sent
        .slice(sentBeforeHiddenClaim)
        .filter((m): m is string => typeof m === 'string')
        .map((m) => JSON.parse(m) as Record<string, unknown>);
      const hiddenActivity = hiddenClaimFrames.filter((m) => m.type === 'activity.update');
      expect(hiddenActivity.length).toBeGreaterThanOrEqual(1);
      expect(hiddenActivity[0]).toMatchObject({
        type: 'activity.update',
        presence: 'background',
        visible: false,
        audio_ready: false,
      });
      expect(hiddenActivity.some((m) => m.audio_ready === true)).toBe(false);
      expect(frames(hidden.sockets[0], 'app.readiness')).toHaveLength(0);

      // Visible tab with suspended output: no positive app.readiness until output is verifiably running.
      setVisibility('visible');
      const suspended = createReadinessHarness(['proactive', 'continuity', 'app_readiness_v1']);
      suspended.audio.outputRunning = false;
      await suspended.controller.connect();
      suspended.controller.claimPlayback();
      vi.advanceTimersByTime(15000);
      expect(frames(suspended.sockets[0], 'app.readiness')).toHaveLength(0);

      suspended.audio.outputRunning = true;
      vi.advanceTimersByTime(5000);
      const resumed = frames(suspended.sockets[0], 'app.readiness');
      expect(resumed).toHaveLength(1);
      expect(resumed[0]).toMatchObject({
        visible: true,
        audio_ready: true,
        mic_state: 'mic_off',
      });
    });

    it('stops while hidden and sends fresh proof immediately on return', async () => {
      const { controller, sockets } = createReadinessHarness(['proactive', 'app_readiness_v1']);
      await controller.connect({ claimPlayback: true });
      expect(frames(sockets[0], 'app.readiness')).toHaveLength(1);
      setVisibility('hidden');
      vi.advanceTimersByTime(30000);
      expect(frames(sockets[0], 'app.readiness')).toHaveLength(1);
      setVisibility('visible');
      expect(frames(sockets[0], 'app.readiness')).toHaveLength(2);
    });

    it('invalidates at the Hub on quiet output loss and resumes only after verified recovery', async () => {
      const { controller, sockets, audio } = createReadinessHarness([
        'proactive',
        'app_readiness_v1',
      ]);
      await controller.connect({ claimPlayback: true });
      expect(frames(sockets[0], 'app.readiness')).toHaveLength(1);

      // Quiet: mic off, no active playback, empty outbox.
      audio.outputRunning = false;
      audio.interruptionListener!();
      const afterLoss = frames(sockets[0], 'app.readiness');
      expect(afterLoss).toHaveLength(2);
      expect(afterLoss[1]).toMatchObject({
        visible: true,
        audio_ready: false,
        mic_state: 'mic_off',
      });
      expect(controller.getState().micState).toBe('mic_off');

      // No renewal while output is down, and a re-arm gesture alone is not recovery.
      vi.advanceTimersByTime(20000);
      expect(frames(sockets[0], 'app.readiness')).toHaveLength(2);
      controller.claimPlayback();
      vi.advanceTimersByTime(5000);
      expect(frames(sockets[0], 'app.readiness')).toHaveLength(2);

      // Verified recovery resumes fresh readiness on the next tick.
      audio.outputRunning = true;
      vi.advanceTimersByTime(5000);
      const resumed = frames(sockets[0], 'app.readiness');
      expect(resumed).toHaveLength(3);
      expect(resumed[2]).toMatchObject({ visible: true, audio_ready: true, mic_state: 'mic_off' });
    });

    it('sends fresh readiness immediately on hands-free hidden-to-visible return, without a mic restart', async () => {
      const { controller, sockets } = createReadinessHarness(['proactive', 'app_readiness_v1']);
      await controller.connect({ claimPlayback: true });
      (controller as unknown as { awayWhileHidden: boolean }).awayWhileHidden = true;
      const before = frames(sockets[0], 'app.readiness').length;
      setVisibility('hidden');
      vi.advanceTimersByTime(3000);
      expect(frames(sockets[0], 'app.readiness')).toHaveLength(before);
      setVisibility('visible');
      // Immediately, before the next 5s tick.
      expect(frames(sockets[0], 'app.readiness')).toHaveLength(before + 1);
      expect(controller.getState().micState).toBe('mic_off');
      expect(frames(sockets[0], 'input.start')).toHaveLength(0);
    });

    it('sends no positive readiness while output is not running, then resumes automatically', async () => {
      const { controller, sockets, audio } = createReadinessHarness([
        'proactive',
        'app_readiness_v1',
      ]);
      audio.outputRunning = false; // starts suspended; no interruption event ever fires
      await controller.connect({ claimPlayback: true });
      controller.claimPlayback(); // unlock attempt that does not resume the context
      vi.advanceTimersByTime(30000);
      expect(frames(sockets[0], 'app.readiness')).toHaveLength(0);

      audio.outputRunning = true; // recovers with no extra click
      vi.advanceTimersByTime(5000);
      const sent = frames(sockets[0], 'app.readiness');
      expect(sent).toHaveLength(1);
      expect(sent[0]).toMatchObject({ visible: true, audio_ready: true, mic_state: 'mic_off' });
      expect(controller.getState().micState).toBe('mic_off');
      expect(frames(sockets[0], 'input.start')).toHaveLength(0);
    });

    it('sends no positive readiness while capture is active in any form', async () => {
      type Priv = { micState: string; acquiringMic: boolean; autoListening: boolean };
      for (const patch of [
        { micState: 'on_device' },
        { micState: 'sending' },
        { acquiringMic: true },
        { autoListening: true },
      ] as Array<Partial<Priv>>) {
        const { controller, sockets } = createReadinessHarness(['proactive', 'app_readiness_v1']);
        await controller.connect({ claimPlayback: true });
        const before = frames(sockets[0], 'app.readiness').length;
        Object.assign(controller as unknown as Priv, patch);
        vi.advanceTimersByTime(20000);
        expect(frames(sockets[0], 'app.readiness'), JSON.stringify(patch)).toHaveLength(before);
        Object.assign(controller as unknown as Priv, {
          micState: 'mic_off',
          acquiringMic: false,
          autoListening: false,
        });
      }
    });

    describe('auto re-arm after output interruption', () => {
      async function interrupted() {
        const h = createReadinessHarness(['proactive', 'app_readiness_v1']);
        await h.controller.connect({ claimPlayback: true });
        h.audio.outputRunning = false;
        h.audio.interruptionListener!();
        vi.advanceTimersByTime(10000);
        const base = frames(h.sockets[0], 'app.readiness').length;
        return { ...h, base };
      }

      it('resumes one fresh positive frame with no gesture and no mic start', async () => {
        const { controller, sockets, audio, base } = await interrupted();
        audio.outputRunning = true;
        vi.advanceTimersByTime(5000);
        const sent = frames(sockets[0], 'app.readiness');
        expect(sent).toHaveLength(base + 1);
        expect(sent.at(-1)).toMatchObject({
          visible: true,
          audio_ready: true,
          mic_state: 'mic_off',
        });
        expect(frames(sockets[0], 'input.start')).toHaveLength(0);
        expect(controller.getState().micState).toBe('mic_off');
      });

      it('does not re-arm after an explicit disarm', async () => {
        const { controller, sockets, audio, base } = await interrupted();
        (controller as unknown as { audioReady: boolean }).audioReady = false;
        audio.outputRunning = true;
        vi.advanceTimersByTime(15000);
        expect(frames(sockets[0], 'app.readiness')).toHaveLength(base);
      });

      it('does not re-arm across a hidden period', async () => {
        const { sockets, audio, base } = await interrupted();
        setVisibility('hidden');
        audio.outputRunning = true;
        setVisibility('visible');
        vi.advanceTimersByTime(15000);
        expect(frames(sockets[0], 'app.readiness')).toHaveLength(base);
      });

      it('does not re-arm when the interruption fires while hidden', async () => {
        const { controller, sockets, audio } = createReadinessHarness([
          'proactive',
          'app_readiness_v1',
        ]);
        await controller.connect({ claimPlayback: true });
        setVisibility('hidden');
        audio.outputRunning = false;
        audio.interruptionListener!();
        audio.outputRunning = true;
        setVisibility('visible');
        vi.advanceTimersByTime(15000);
        const positives = frames(sockets[0], 'app.readiness').filter((f) => f.audio_ready === true);
        expect(positives).toHaveLength(1); // only the initial frame before hiding
        expect(frames(sockets[0], 'input.start')).toHaveLength(0);
      });

      it('does not re-arm on teardown or a new epoch', async () => {
        const { controller, sockets, audio } = await interrupted();
        sockets[0].drop(1006, 'network_drop');
        audio.outputRunning = true;
        await controller.connect(); // new epoch, no claimPlayback gesture
        vi.advanceTimersByTime(15000);
        expect(sockets).toHaveLength(2);
        expect(frames(sockets[1], 'app.readiness')).toHaveLength(0);
      });
    });

    it('never renews when the engine cannot report output state', async () => {
      const { controller, sockets, audio } = createReadinessHarness([
        'proactive',
        'app_readiness_v1',
      ]);
      Object.defineProperty(audio, 'isOutputRunning', { value: undefined });
      await controller.connect({ claimPlayback: true });
      vi.advanceTimersByTime(30000);
      expect(frames(sockets[0], 'app.readiness')).toHaveLength(0);
    });

    it('stops renewing when the transport closes', async () => {
      const { controller, sockets } = createReadinessHarness(['proactive', 'app_readiness_v1']);
      await controller.connect({ claimPlayback: true });
      sockets[0].drop(1006, 'network_drop');
      vi.advanceTimersByTime(30000);
      expect(frames(sockets[0], 'app.readiness')).toHaveLength(1);
    });
  });

  describe('local input meter', () => {
    const frame = (value: number) => new Uint8Array(new Int16Array(480).fill(value).buffer);

    async function startSending() {
      vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'Date'] });
      const h = createHarness();
      const stream = new FakeMediaStream(1);
      stream.tracks[0].label = 'USB Headset';
      h.audio.acquireImpl = () => Promise.resolve(stream as unknown as MediaStream);
      await h.controller.beginPushToTalk();
      expect(h.controller.getState().micState).toBe('sending');
      return { ...h, stream, track: stream.tracks[0] };
    }

    afterEach(() => {
      vi.useRealTimers();
    });

    it('reports label and level from converted frames, and no_frames only after warm-up', async () => {
      const { controller } = await startSending();
      expect(controller.getState().inputMeter).toMatchObject({
        deviceLabel: 'USB Headset',
        warmingUp: true,
        bucket: 0,
      });
      vi.advanceTimersByTime(400);
      expect(controller.getState().inputMeter?.warmingUp).toBe(true);
      vi.advanceTimersByTime(600);
      expect(controller.getState().inputMeter).toMatchObject({
        status: 'no_frames',
        warmingUp: false,
      });
    });

    it('tracks active, quiet and exact_zero from emitted frames and notifies listeners', async () => {
      const { controller, audio } = await startSending();
      const seen: string[] = [];
      controller.subscribe((st) => {
        if (st.inputMeter) seen.push(st.inputMeter.status);
      });
      audio.emitPcm!(frame(8000), { sourcePeak: 0.3 });
      vi.advanceTimersByTime(100);
      expect(controller.getState().inputMeter).toMatchObject({ status: 'active' });
      expect(controller.getState().inputMeter?.bucket).toBeGreaterThanOrEqual(2);
      expect(controller.inputDiagnostics).toMatchObject({ sourceExactZero: false });

      vi.advanceTimersByTime(2000);
      for (let i = 0; i < 50; i++) {
        audio.emitPcm!(frame(0), { sourcePeak: 0.3 });
        vi.advanceTimersByTime(20);
      }
      vi.advanceTimersByTime(600);
      for (let i = 0; i < 30; i++) {
        audio.emitPcm!(frame(0), { sourcePeak: 0.3 });
        vi.advanceTimersByTime(20);
      }
      expect(controller.getState().inputMeter?.status).toBe('exact_zero');
      expect(controller.inputDiagnostics).toMatchObject({
        convertedExactZero: true,
        sourceExactZero: false,
      });
      expect(seen).toContain('active');
      expect(seen).toContain('exact_zero');
    });

    it('reflects track mute and unmute events', async () => {
      const { controller, track } = await startSending();
      track.muted = true;
      track.dispatch('mute');
      expect(controller.getState().inputMeter?.status).toBe('muted');
      track.muted = false;
      track.dispatch('unmute');
      expect(controller.getState().inputMeter?.status).not.toBe('muted');
    });

    it('clears the meter immediately on stop and removes mute listeners', async () => {
      const { controller, audio, track } = await startSending();
      audio.emitPcm!(frame(8000));
      controller.endPushToTalk('release', 'commit');
      expect(controller.getState().inputMeter).toBeNull();
      expect(controller.inputDiagnostics).toBeNull();
      vi.advanceTimersByTime(5000);
      track.muted = true;
      track.dispatch('mute');
      expect(controller.getState().inputMeter).toBeNull();
    });

    it('does not change what is sent: every frame is forwarded and input.end commits', async () => {
      const { controller, audio, sockets } = await startSending();
      audio.emitPcm!(frame(0), { sourcePeak: 0 });
      audio.emitPcm!(frame(5), { sourcePeak: 0.5 });
      audio.emitPcm!(frame(8000));
      controller.endPushToTalk('release', 'commit');
      const bin = sockets[0].sent.filter((m) => m instanceof ArrayBuffer);
      expect(bin).toHaveLength(3);
      const msgs = sockets[0].sent
        .filter((m): m is string => typeof m === 'string')
        .map((m) => JSON.parse(m) as Record<string, unknown>);
      expect(msgs.find((m) => m.type === 'input.end')).toMatchObject({ disposition: 'commit' });
    });

    it('publishes the meter to the toolbar snapshot and clears it on stop', async () => {
      const { controller, audio } = await startSending();
      const { getVoiceChromeSnapshot } = await import('./voice-events.js');
      audio.emitPcm!(frame(16000), { sourcePeak: 0.5 });
      vi.advanceTimersByTime(100);
      const loud = getVoiceChromeSnapshot().inputMeter;
      expect(loud?.status).toBe('active');
      expect(loud?.level).toBeGreaterThan(0.5);
      // Meter stays published while capturing.
      vi.advanceTimersByTime(1700);
      const mid = getVoiceChromeSnapshot().inputMeter;
      expect(mid).not.toBeNull();
      controller.endPushToTalk('release', 'commit');
      expect(getVoiceChromeSnapshot().inputMeter).toBeNull();
    });

    it('drains the published level to zero within 350 ms of silence at 50 ms ticks', async () => {
      const { audio } = await startSending();
      const { getVoiceChromeSnapshot } = await import('./voice-events.js');
      audio.emitPcm!(frame(32767), { sourcePeak: 1 });
      vi.advanceTimersByTime(50);
      expect(getVoiceChromeSnapshot().inputMeter?.level).toBe(1);
      let elapsed = 0;
      while ((getVoiceChromeSnapshot().inputMeter?.level ?? 0) > 0 && elapsed < 1000) {
        vi.advanceTimersByTime(50);
        elapsed += 50;
      }
      expect(getVoiceChromeSnapshot().inputMeter?.level).toBe(0);
      expect(elapsed).toBeLessThanOrEqual(350);
    });

    it('keeps quiet audio quiet and flips to no_frames when frames stall', async () => {
      const { audio } = await startSending();
      const { getVoiceChromeSnapshot } = await import('./voice-events.js');
      vi.advanceTimersByTime(800);
      for (let i = 0; i < 20; i++) {
        audio.emitPcm!(frame(200), { sourcePeak: 0.01 });
        vi.advanceTimersByTime(50);
        expect(getVoiceChromeSnapshot().inputMeter).toMatchObject({ status: 'quiet' });
        expect(getVoiceChromeSnapshot().inputMeter?.level).toBeGreaterThan(0);
      }
      vi.advanceTimersByTime(600);
      expect(getVoiceChromeSnapshot().inputMeter?.status).toBe('no_frames');
    });

    it('clears the meter on stop with no lingering decay', async () => {
      const { controller, audio } = await startSending();
      const { getVoiceChromeSnapshot } = await import('./voice-events.js');
      audio.emitPcm!(frame(32767), { sourcePeak: 1 });
      vi.advanceTimersByTime(50);
      controller.endPushToTalk('release', 'commit');
      expect(getVoiceChromeSnapshot().inputMeter).toBeNull();
      vi.advanceTimersByTime(500);
      expect(getVoiceChromeSnapshot().inputMeter).toBeNull();
    });

    it('keeps the label out of every outbound message', async () => {
      const { controller, audio, sockets } = await startSending();
      audio.emitPcm!(frame(8000), { sourcePeak: 0.3 });
      controller.endPushToTalk('release', 'commit');
      const text = sockets[0].sent.filter((m): m is string => typeof m === 'string').join('');
      expect(text).not.toContain('USB Headset');
      expect(text).not.toContain('sourcePeak');
    });
  });

  describe('offer status (offer_status_v1) and caption-duplication prevention', () => {
    function createOfferHarness() {
      const audio = new FakeAudioEngine();
      const sockets: MockSocket[] = [];
      const controller = new VoiceController({
        audioEngine: audio,
        autoTurnsEnabled: () => false,
        wsOptions: {
          url: 'ws://localhost:8080/api/v1/voice/ws',
          wsFactory: () => {
            const s = new MockSocket();
            sockets.push(s);
            return s as unknown as WebSocket;
          },
        },
      });
      controllers.push(controller);
      return { controller, audio, sockets };
    }

    function sendControl(socket: MockSocket, msg: Record<string, unknown>) {
      socket.receive(JSON.stringify(msg));
    }

    function sendReady(
      socket: MockSocket,
      options: { offerStatusV1?: boolean; epoch?: number } = {}
    ) {
      socket.readyState = MockSocket.OPEN;
      socket.onopen?.(new Event('open'));
      sendControl(socket, {
        v: 1,
        type: 'session.ready',
        capabilities: ['spoken_confirm_v1'],
        session_id: 'vs_offer_1',
        epoch: options.epoch ?? 1,
        audio: defaultAudioFormat(),
        credit_window_frames: 12,
        idle_timeout_ms: 60000,
        pending_count: 0,
        reconciled: true,
        ...(options.offerStatusV1 ? { offer_status_v1: true } : {}),
      });
    }

    function sendReplyCard(
      socket: MockSocket,
      id: string,
      seq: number,
      state:
        | 'pending'
        | 'queued'
        | 'playing'
        | 'interrupted'
        | 'completed'
        | 'speech_failed' = 'pending',
      sender = 'build-red'
    ) {
      sendControl(socket, {
        v: 1,
        type: 'reply.card',
        epoch: 1,
        message_id: id,
        sender,
        project: 'alpha',
        summary: `Synthetic reply ${id}`,
        arrival_seq: seq,
        playback_state: state,
      });
    }

    it('advertises offer_status_v1 in session.hello and excludes offers from playbackMessageIds', async () => {
      const { controller, audio, sockets } = createOfferHarness();
      const connectP = controller.connect();
      sendReady(sockets[0], { offerStatusV1: true });
      await connectP;

      const hello = JSON.parse(sockets[0].sent[0] as string) as { capabilities?: string[] };
      expect(hello.capabilities).toContain('offer_status_v1');

      sendReplyCard(sockets[0], 'msg_1', 1);
      sendReplyCard(sockets[0], 'msg_2', 2);

      // Spoken catch-up offer: playback.start(kind=catchup_offer) + caption.update.
      sendControl(sockets[0], {
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_catchup_1',
        stream_id: 1,
        generation: 1,
        kind: 'catchup_offer',
        message_ids: ['msg_1', 'msg_2'],
        audio: defaultAudioFormat(),
        start_seq: 0,
      });
      sendControl(sockets[0], {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_offer_1',
        seq: 1,
        text: 'You have 2 replies waiting. Select a reply to play it.',
        final: true,
        playback_id: 'pb_catchup_1',
        generation: 1,
        offer_kind: 'catchup_offer',
        message_ids: ['msg_1', 'msg_2'],
      });

      const state = controller.getState();
      expect(state.playbackMessageIds['pb_catchup_1']).toBeUndefined();
      expect(state.captions).toHaveLength(0);
      expect(state.catchupNotice).toMatchObject({
        kind: 'catchup_offer',
        messageIds: ['msg_1', 'msg_2'],
        text: 'You have 2 replies waiting. Select a reply to play it.',
        audioSuppressed: false,
      });
      expect(audio.streamsCreated).toHaveLength(0);

      // Ordinary reply playback still populates playbackMessageIds and captions unchanged.
      sendControl(sockets[0], {
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_reply_1',
        stream_id: 2,
        generation: 2,
        kind: 'reply',
        message_ids: ['msg_1'],
        audio: defaultAudioFormat(),
        start_seq: 0,
      });
      sendControl(sockets[0], {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_reply_1',
        seq: 2,
        text: 'Synthetic reply msg_1 spoken caption.',
        final: true,
        playback_id: 'pb_reply_1',
        generation: 2,
      });
      expect(controller.getState().playbackMessageIds['pb_reply_1']).toEqual(['msg_1']);
      expect(controller.getState().captions).toHaveLength(1);
    });

    it('routes spoken offers cleanly against older Hubs without offer_status_v1', async () => {
      const { controller, sockets } = createOfferHarness();
      const connectP = controller.connect();
      sendReady(sockets[0], { offerStatusV1: false });
      await connectP;

      sendReplyCard(sockets[0], 'msg_old_1', 1);
      sendControl(sockets[0], {
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_old_offer',
        stream_id: 1,
        generation: 1,
        kind: 'catchup_offer',
        message_ids: ['msg_old_1'],
        audio: defaultAudioFormat(),
        start_seq: 0,
      });
      // Old Hub sends caption.update with playback_id only (no offer_kind / message_ids).
      sendControl(sockets[0], {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_old_1',
        seq: 1,
        text: 'Would you like to hear it now?',
        final: true,
        playback_id: 'pb_old_offer',
        generation: 1,
      });

      const state = controller.getState();
      expect(state.playbackMessageIds['pb_old_offer']).toBeUndefined();
      expect(state.captions).toHaveLength(0);
      expect(state.catchupNotice).toMatchObject({
        kind: 'catchup_offer',
        messageIds: ['msg_old_1'],
        text: 'You have 1 reply waiting. Select a reply to play it.',
        audioSuppressed: false,
      });
    });

    it('recalculates stale counts (2->1->0) and drops late offers after dismissal silently', async () => {
      const { controller, audio, sockets } = createOfferHarness();
      const connectP = controller.connect();
      sendReady(sockets[0], { offerStatusV1: true });
      await connectP;

      sendReplyCard(sockets[0], 'msg_a', 1);
      sendReplyCard(sockets[0], 'msg_b', 2);

      // Suppressed catch-up offer (no playback.start, no playback_id).
      sendControl(sockets[0], {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_sup_1',
        seq: 1,
        text: 'You have 2 replies waiting. Select a reply to play it.',
        final: true,
        offer_kind: 'catchup_offer',
        message_ids: ['msg_a', 'msg_b'],
      });
      expect(controller.getState().catchupNotice).toMatchObject({
        messageIds: ['msg_a', 'msg_b'],
        text: 'You have 2 replies waiting. Select a reply to play it.',
        audioSuppressed: true,
      });
      expect(controller.getState().error).toBeNull();
      expect(audio.enqueuedFrames).toHaveLength(0);

      // Dismissing msg_a shrinks count 2 -> 1 after HTTP ack.
      const prevFetch = globalThis.fetch;
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL) => {
          const url =
            typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
          if (url.includes('/ack')) {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  id: 'rep_a',
                  message_id: 'msg_a',
                  state: 'acknowledged',
                  outcome: 'dismissed',
                  revision: 2,
                }),
                { status: 200 }
              )
            );
          }
          return Promise.resolve(
            new Response(
              JSON.stringify({
                revision: 1,
                total_pending_count: 2,
                replies: [
                  {
                    id: 'rep_a',
                    messageId: 'msg_a',
                    senderAgentSlug: 'agent-a',
                    body: 'A',
                    state: 'pending',
                    createdAt: '2026-06-01T10:00:00Z',
                  },
                  {
                    id: 'rep_b',
                    messageId: 'msg_b',
                    senderAgentSlug: 'agent-b',
                    body: 'B',
                    state: 'pending',
                    createdAt: '2026-06-01T10:01:00Z',
                  },
                ],
              }),
              { status: 200 }
            )
          );
        })
      );
      await controller.dismissCard('msg_a');
      vi.stubGlobal('fetch', prevFetch);
      expect(controller.getState().catchupNotice).toMatchObject({
        messageIds: ['msg_b'],
        text: 'You have 1 reply waiting. Select a reply to play it.',
      });

      // Late offer still naming ['msg_a', 'msg_b'] recomputes strictly from liveIds -> 1.
      sendControl(sockets[0], {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_sup_late',
        seq: 2,
        text: 'You have 2 replies waiting. Select a reply to play it.',
        final: true,
        offer_kind: 'catchup_offer',
        message_ids: ['msg_a', 'msg_b'],
      });
      expect(controller.getState().catchupNotice).toMatchObject({
        messageIds: ['msg_b'],
        text: 'You have 1 reply waiting. Select a reply to play it.',
      });

      // Dismissing msg_b clears catchupNotice to null (1 -> 0).
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL) => {
          const url =
            typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
          if (url.includes('/ack')) {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  id: 'rep_b',
                  message_id: 'msg_b',
                  state: 'acknowledged',
                  outcome: 'dismissed',
                  revision: 3,
                }),
                { status: 200 }
              )
            );
          }
          return Promise.resolve(
            new Response(JSON.stringify({ revision: 2, total_pending_count: 1, replies: [] }), {
              status: 200,
            })
          );
        })
      );
      await controller.dismissCard('msg_b');
      vi.stubGlobal('fetch', prevFetch);
      expect(controller.getState().catchupNotice).toBeNull();

      // Late offer after all cards dismissed drops silently (no stale prompt, no mic, no audio).
      sendControl(sockets[0], {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_sup_stale',
        seq: 3,
        text: 'You have 2 replies waiting. Select a reply to play it.',
        final: true,
        offer_kind: 'catchup_offer',
        message_ids: ['msg_a', 'msg_b'],
      });
      expect(controller.getState().catchupNotice).toBeNull();
      expect(controller.getState().captions).toHaveLength(0);
      expect(audio.streamsCreated).toHaveLength(0);
      expect(audio.enqueuedFrames).toHaveLength(0);
    });

    it('auto-clears offer notices on Play, completion, disconnect, and reconnect', async () => {
      const { controller, sockets } = createOfferHarness();
      const connectP = controller.connect();
      sendReady(sockets[0], { offerStatusV1: true });
      await connectP;

      sendReplyCard(sockets[0], 'msg_r1', 1, 'interrupted', 'build-red');
      sendReplyCard(sockets[0], 'msg_r2', 2, 'pending', 'build-blue');

      sendControl(sockets[0], {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_rem_1',
        seq: 1,
        text: 'Playback paused. Select Play to hear the reply from build red again.',
        final: true,
        offer_kind: 'remainder_offer',
        message_ids: ['msg_r1'],
      });
      expect(controller.getState().remainderNotices['msg_r1']).toMatchObject({
        kind: 'remainder_offer',
        text: 'Playback paused. Select Play to hear the reply from build red again.',
        audioSuppressed: true,
      });

      // Selecting Play clears remainder notice immediately.
      controller.selectCard('msg_r1');
      expect(controller.getState().remainderNotices['msg_r1']).toBeUndefined();

      // Completing a card clears catch-up reference.
      sendControl(sockets[0], {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_cu_2',
        seq: 2,
        text: 'You have 1 reply waiting. Select a reply to play it.',
        final: true,
        offer_kind: 'catchup_offer',
        message_ids: ['msg_r2'],
      });
      expect(controller.getState().catchupNotice).not.toBeNull();
      sendReplyCard(sockets[0], 'msg_r2', 2, 'completed', 'build-blue');
      expect(controller.getState().catchupNotice).toBeNull();

      // Disconnect clears active offer notices.
      sendReplyCard(sockets[0], 'msg_r3', 3, 'pending', 'build-green');
      sendControl(sockets[0], {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_cu_3',
        seq: 3,
        text: 'You have 1 reply waiting. Select a reply to play it.',
        final: true,
        offer_kind: 'catchup_offer',
        message_ids: ['msg_r3'],
      });
      expect(controller.getState().catchupNotice).not.toBeNull();
      sockets[0].drop(1006, 'network_drop');
      expect(controller.getState().catchupNotice).toBeNull();
      expect(controller.getState().remainderNotices).toEqual({});

      // Reconnect starts clean with zero stale notices.
      const reconnectP = controller.connect();
      sendReady(sockets[1], { offerStatusV1: true, epoch: 2 });
      await reconnectP;
      expect(controller.getState().catchupNotice).toBeNull();
      expect(controller.getState().remainderNotices).toEqual({});
    });
  });

  describe('grouped catch-up recap (ptone/scion#12600)', () => {
    function setupConnected(autoTurns = false) {
      const audio = new FakeAudioEngine();
      const sockets: MockSocket[] = [];
      const controller = new VoiceController({
        audioEngine: audio,
        wsOptions: {
          wsFactory: () => {
            const s = new MockSocket();
            sockets.push(s);
            return s as unknown as WebSocket;
          },
        },
        autoTurnsEnabled: () => autoTurns,
      });
      const connectP = controller.connect();
      const sock = sockets[0];
      sock.onopen?.(new Event('open'));
      sock.onmessage?.({
        data: JSON.stringify({
          v: 1,
          type: 'session.ready',
          capabilities: ['spoken_confirm_v1'],
          session_id: 'vs_recap_ctrl',
          epoch: 1,
          audio: defaultAudioFormat(),
          credit_window_frames: 12,
          idle_timeout_ms: 60000,
          pending_count: 3,
          reconciled: true,
          catchup_recap_v1: true,
        }),
      } as MessageEvent);
      return { audio, sock, controller, connectP };
    }

    function sendMsg(sock: MockSocket, obj: Record<string, unknown>): void {
      sock.onmessage?.({ data: JSON.stringify(obj) } as MessageEvent);
    }

    function sendGardenCards(sock: MockSocket): void {
      const items = [
        { id: 'msg_w', seq: 1, summary: 'Basil for the window.' },
        { id: 'msg_p', seq: 2, summary: 'Mint for the patio.' },
        { id: 'msg_b', seq: 3, summary: 'Thyme for the border.' },
      ];
      for (const item of items) {
        sendMsg(sock, {
          v: 1,
          type: 'reply.card',
          epoch: 1,
          message_id: item.id,
          sender: 'garden-planner',
          project: 'yard',
          summary: item.summary,
          arrival_seq: item.seq,
          playback_state: 'pending',
        });
      }
    }

    it('routes catchup_recap into catchupRecap without duplicating captions onto source cards', async () => {
      const { sock, controller, connectP } = setupConnected();
      await connectP;

      const hello = JSON.parse(sock.sent[0] as string) as { capabilities?: string[] };
      expect(hello.capabilities).toContain('catchup_recap_v1');

      sendGardenCards(sock);
      sendMsg(sock, {
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_recap_1',
        stream_id: 1,
        generation: 1,
        kind: 'catchup_recap',
        message_ids: ['msg_w', 'msg_p', 'msg_b'],
        audio: defaultAudioFormat(),
        total_frames: 2,
        start_seq: 0,
      });
      sendMsg(sock, {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_recap_1',
        seq: 1,
        text: 'The garden planner picked basil for the window, mint for the patio, and thyme for the border.',
        final: true,
        playback_id: 'pb_recap_1',
        generation: 1,
        recap_id: 'recap_0001',
        recap_status: 'playing',
        message_ids: ['msg_w', 'msg_p', 'msg_b'],
      });

      let st = controller.getState();
      expect(st.playbackMessageIds['pb_recap_1']).toBeUndefined();
      expect(st.captions).toHaveLength(0);
      expect(st.catchupRecap).toEqual({
        recapId: 'recap_0001',
        messageIds: ['msg_w', 'msg_p', 'msg_b'],
        text: 'The garden planner picked basil for the window, mint for the patio, and thyme for the border.',
        status: 'playing',
        audioSuppressed: false,
        epoch: 1,
        playbackId: 'pb_recap_1',
        generation: 1,
      });
      // No card has recap_outcome while still playing, and no card has duplicated captions.
      expect(st.replyCards.every((c) => c.recap_outcome === undefined)).toBe(true);
      for (const item of st.feedItems) {
        if (item.kind === 'standalone_reply') {
          expect(item.reply.captions).toHaveLength(0);
        }
      }

      // Hide is a no-op while playing.
      controller.hideCatchupRecap();
      expect(controller.getState().catchupRecap?.status).toBe('playing');

      // Completion marks included source cards recap_outcome="completed" while keeping them unplayed.
      sendMsg(sock, {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_recap_2',
        seq: 2,
        text: 'The garden planner picked basil for the window, mint for the patio, and thyme for the border.',
        final: true,
        recap_id: 'recap_0001',
        recap_status: 'completed',
        message_ids: ['msg_w', 'msg_p', 'msg_b'],
      });
      st = controller.getState();
      expect(st.catchupRecap?.status).toBe('completed');
      expect(st.replyCards.every((c) => c.recap_outcome === 'completed')).toBe(true);
      expect(st.replyCards.every((c) => c.playback_state === 'pending')).toBe(true);

      // Hide removes banner locally once completed without dismissing source cards.
      controller.hideCatchupRecap();
      expect(controller.getState().catchupRecap).toBeNull();
      expect(controller.getState().replyCards).toHaveLength(3);
      controller.destroyForTests();
    });

    it('stops playing recap via session.cancel and sets status to stopped (not paused)', async () => {
      const { audio, sock, controller, connectP } = setupConnected();
      await connectP;
      sendGardenCards(sock);

      sendMsg(sock, {
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_recap_stop',
        stream_id: 1,
        generation: 2,
        kind: 'catchup_recap',
        message_ids: ['msg_w', 'msg_p', 'msg_b'],
        audio: defaultAudioFormat(),
        total_frames: 4,
        start_seq: 0,
      });
      sendMsg(sock, {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_stop_1',
        seq: 1,
        text: 'The garden planner picked basil for the window.',
        final: true,
        recap_id: 'recap_stop',
        recap_status: 'playing',
        message_ids: ['msg_w', 'msg_p', 'msg_b'],
      });

      sock.sent.length = 0;
      controller.stopCatchupRecap();
      expect(audio.flushedMinGenerations).toContain(3);
      expect(controller.getState().playbackActive).toBe(false);
      expect(controller.getState().catchupRecap?.status).toBe('stopped');
      expect(controller.getState().replyCards.every((c) => c.recap_outcome === undefined)).toBe(
        true
      );
      const sentOnStop = sock.sent
        .filter((m): m is string => typeof m === 'string')
        .map(
          (s) =>
            JSON.parse(s) as {
              type: string;
              reason?: string;
              playback_id?: string;
              generation?: number;
              status?: string;
            }
        );
      expect(sentOnStop.filter((m) => m.type === 'playback.ack')).toHaveLength(0);
      expect(sentOnStop).toEqual([
        {
          v: 1,
          type: 'session.cancel',
          epoch: 1,
          generation: 2,
          reason: 'recap_explicit_stop',
          playback_id: 'pb_recap_stop',
        },
      ]);

      // Trailing audio frame for the stopped generation is dropped silently by the fence.
      sock.receive(
        encodeAudioFrame({
          version: 1,
          kind: FrameKind.Playback,
          flags: FrameFlags.None,
          streamId: 1,
          epoch: 1,
          generation: 2,
          sequence: 0,
          payload: new Uint8Array(960),
        })
      );
      expect(audio.enqueuedFrames).toHaveLength(0);
      expect(controller.getState().error).toBeNull();
      controller.destroyForTests();
    });

    it('stops active catchup_recap via stopPlayback(user_stop) with session.cancel only and preserves flush and generation fence', async () => {
      const { audio, sock, controller, connectP } = setupConnected();
      await connectP;
      sendGardenCards(sock);

      sendMsg(sock, {
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_recap_user_stop',
        stream_id: 1,
        generation: 3,
        kind: 'catchup_recap',
        message_ids: ['msg_w', 'msg_p', 'msg_b'],
        audio: defaultAudioFormat(),
        total_frames: 4,
        start_seq: 0,
      });
      sendMsg(sock, {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_user_stop_1',
        seq: 1,
        text: 'The garden planner picked basil for the window.',
        final: true,
        recap_id: 'recap_user_stop',
        recap_status: 'playing',
        message_ids: ['msg_w', 'msg_p', 'msg_b'],
      });
      // Deliver one partial frame before explicit Stop to verify post-progress behavior too.
      sock.receive(
        encodeAudioFrame({
          version: 1,
          kind: FrameKind.Playback,
          flags: FrameFlags.None,
          streamId: 1,
          epoch: 1,
          generation: 3,
          sequence: 0,
          payload: new Uint8Array(960),
        })
      );
      audio.renderedCallback?.(3, 0, 0);
      expect(audio.enqueuedFrames).toHaveLength(1);

      sock.sent.length = 0;
      controller.stopPlayback('user_stop');
      expect(audio.flushedMinGenerations).toContain(4);
      expect(controller.getState().playbackActive).toBe(false);

      const sentOnStop = sock.sent
        .filter((m): m is string => typeof m === 'string')
        .map((s) => JSON.parse(s) as Record<string, unknown>);
      expect(sentOnStop.filter((m) => m.type === 'playback.ack')).toHaveLength(0);
      expect(sentOnStop).toEqual([
        {
          v: 1,
          type: 'session.cancel',
          epoch: 1,
          generation: 3,
          reason: 'user_stop',
          playback_id: 'pb_recap_user_stop',
        },
      ]);

      // Trailing frame for generation 3 is dropped by the generation fence (minGeneration = 4).
      sock.receive(
        encodeAudioFrame({
          version: 1,
          kind: FrameKind.Playback,
          flags: FrameFlags.None,
          streamId: 1,
          epoch: 1,
          generation: 3,
          sequence: 1,
          payload: new Uint8Array(960),
        })
      );
      expect(audio.enqueuedFrames).toHaveLength(1);

      // Hub settles stopped cleanly without any trailing stale_generation error.
      sendMsg(sock, {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_user_stop_2',
        seq: 2,
        text: 'The garden planner picked basil for the window.',
        final: true,
        recap_id: 'recap_user_stop',
        recap_status: 'stopped',
        message_ids: ['msg_w', 'msg_p', 'msg_b'],
      });
      sendMsg(sock, {
        v: 1,
        type: 'playback.end',
        epoch: 1,
        playback_id: 'pb_recap_user_stop',
        generation: 3,
        reason: 'cancelled',
      });
      expect(controller.getState().catchupRecap?.status).toBe('stopped');
      expect(controller.getState().error).toBeNull();
      controller.destroyForTests();
    });

    it('keeps playback.ack(interrupted) before session.cancel for non-recap Stop and non-explicit catchup_recap interruptions', async () => {
      // 1. Non-recap (reply) explicit Stop remains unchanged: ack(interrupted) then cancel(user_stop).
      {
        const { audio, sock, controller, connectP } = setupConnected();
        await connectP;
        sendMsg(sock, {
          v: 1,
          type: 'playback.start',
          epoch: 1,
          playback_id: 'pb_reply_stop',
          stream_id: 1,
          generation: 1,
          kind: 'reply',
          message_ids: ['msg_w'],
          audio: defaultAudioFormat(),
          total_frames: 4,
          start_seq: 0,
        });
        sock.sent.length = 0;
        controller.stopPlayback('user_stop');
        expect(audio.flushedMinGenerations).toContain(2);
        const sent = sock.sent
          .filter((m): m is string => typeof m === 'string')
          .map((s) => JSON.parse(s) as { type: string; status?: string; reason?: string });
        expect(sent.map((m) => m.type)).toEqual(['playback.ack', 'session.cancel']);
        expect(sent[0]).toMatchObject({
          type: 'playback.ack',
          playback_id: 'pb_reply_stop',
          generation: 1,
          status: 'interrupted',
        });
        expect(sent[1]).toMatchObject({
          type: 'session.cancel',
          playback_id: 'pb_reply_stop',
          generation: 1,
          reason: 'user_stop',
        });
        controller.destroyForTests();
      }

      // 2. Active catchup_recap barge-in remains unchanged: ack(interrupted) then cancel(user_toggle_barge_in).
      {
        const { audio, sock, controller, connectP } = setupConnected();
        await connectP;
        sendGardenCards(sock);
        sendMsg(sock, {
          v: 1,
          type: 'playback.start',
          epoch: 1,
          playback_id: 'pb_recap_barge',
          stream_id: 1,
          generation: 2,
          kind: 'catchup_recap',
          message_ids: ['msg_w', 'msg_p', 'msg_b'],
          audio: defaultAudioFormat(),
          total_frames: 4,
          start_seq: 0,
        });
        sock.sent.length = 0;
        await controller.toggleTalk();
        expect(audio.flushedMinGenerations).toContain(3);
        const sent = sock.sent
          .filter((m): m is string => typeof m === 'string')
          .map((s) => JSON.parse(s) as { type: string; status?: string; reason?: string })
          .filter((m) => m.type === 'playback.ack' || m.type === 'session.cancel');
        expect(sent.map((m) => m.type)).toEqual(['playback.ack', 'session.cancel']);
        expect(sent[0]).toMatchObject({
          type: 'playback.ack',
          playback_id: 'pb_recap_barge',
          generation: 2,
          status: 'interrupted',
        });
        expect(sent[1]).toMatchObject({
          type: 'session.cancel',
          playback_id: 'pb_recap_barge',
          generation: 2,
          reason: 'user_toggle_barge_in',
        });
        controller.destroyForTests();
      }

      // 3. Active catchup_recap visibility loss (page_hidden) remains unchanged.
      {
        setVoicePreferences({ mode: 'toggle_talk' });
        setVoiceTurnDetection('auto');
        const { audio, sock, controller, connectP } = setupConnected(true);
        try {
          await connectP;
          sendGardenCards(sock);
          sendMsg(sock, {
            v: 1,
            type: 'playback.start',
            epoch: 1,
            playback_id: 'pb_recap_hidden',
            stream_id: 1,
            generation: 3,
            kind: 'catchup_recap',
            message_ids: ['msg_w', 'msg_p', 'msg_b'],
            audio: defaultAudioFormat(),
            total_frames: 4,
            start_seq: 0,
          });
          sock.sent.length = 0;
          Object.defineProperty(document, 'visibilityState', {
            value: 'hidden',
            configurable: true,
          });
          document.dispatchEvent(new Event('visibilitychange'));
          Object.defineProperty(document, 'visibilityState', {
            value: 'visible',
            configurable: true,
          });
          expect(audio.flushedMinGenerations).toContain(4);
          const sent = sock.sent
            .filter((m): m is string => typeof m === 'string')
            .map((s) => JSON.parse(s) as { type: string; status?: string; reason?: string })
            .filter((m) => m.type === 'playback.ack' || m.type === 'session.cancel');
          expect(sent.map((m) => m.type)).toEqual(['playback.ack', 'session.cancel']);
          expect(sent[0]).toMatchObject({
            type: 'playback.ack',
            playback_id: 'pb_recap_hidden',
            generation: 3,
            status: 'interrupted',
          });
          expect(sent[1]).toMatchObject({
            type: 'session.cancel',
            playback_id: 'pb_recap_hidden',
            generation: 3,
            reason: 'page_hidden',
          });
        } finally {
          setVoiceTurnDetection('manual');
          controller.destroyForTests();
        }
      }

      // 4. Active catchup_recap audio output interruption (audio_interrupted) remains unchanged.
      {
        const { audio, sock, controller, connectP } = setupConnected();
        await connectP;
        sendGardenCards(sock);
        sendMsg(sock, {
          v: 1,
          type: 'playback.start',
          epoch: 1,
          playback_id: 'pb_recap_audio_err',
          stream_id: 1,
          generation: 4,
          kind: 'catchup_recap',
          message_ids: ['msg_w', 'msg_p', 'msg_b'],
          audio: defaultAudioFormat(),
          total_frames: 4,
          start_seq: 0,
        });
        sock.sent.length = 0;
        audio.interruptionListener?.();
        expect(audio.flushedMinGenerations).toContain(5);
        const sent = sock.sent
          .filter((m): m is string => typeof m === 'string')
          .map((s) => JSON.parse(s) as { type: string; status?: string; reason?: string })
          .filter((m) => m.type === 'playback.ack' || m.type === 'session.cancel');
        expect(sent.map((m) => m.type)).toEqual(['playback.ack', 'session.cancel']);
        expect(sent[0]).toMatchObject({
          type: 'playback.ack',
          playback_id: 'pb_recap_audio_err',
          generation: 4,
          status: 'interrupted',
        });
        expect(sent[1]).toMatchObject({
          type: 'session.cancel',
          playback_id: 'pb_recap_audio_err',
          generation: 4,
          reason: 'audio_interrupted',
        });
        controller.destroyForTests();
      }
    });

    it('clears stale combined recap immediately on mid-playback source dismiss or access loss', async () => {
      const { audio, sock, controller, connectP } = setupConnected();
      await connectP;
      sendGardenCards(sock);

      sendMsg(sock, {
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_recap_dismiss',
        stream_id: 1,
        generation: 1,
        kind: 'catchup_recap',
        message_ids: ['msg_w', 'msg_p', 'msg_b'],
        audio: defaultAudioFormat(),
        total_frames: 4,
        start_seq: 0,
      });
      sendMsg(sock, {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_d_1',
        seq: 1,
        text: 'The garden planner picked basil for the window, mint for the patio, and thyme for the border.',
        final: true,
        recap_id: 'recap_d',
        recap_status: 'playing',
        message_ids: ['msg_w', 'msg_p', 'msg_b'],
      });

      const prevFetch = globalThis.fetch;
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL) => {
          const url =
            typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
          if (url.includes('/ack')) {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  id: 'rep_w',
                  message_id: 'msg_w',
                  state: 'acknowledged',
                  outcome: 'dismissed',
                  revision: 2,
                }),
                { status: 200 }
              )
            );
          }
          return Promise.resolve(
            new Response(
              JSON.stringify({
                revision: 1,
                total_pending_count: 3,
                replies: [
                  {
                    id: 'rep_w',
                    messageId: 'msg_w',
                    senderAgentSlug: 'garden-planner',
                    body: 'W',
                    state: 'pending',
                    createdAt: '2026-06-01T10:00:00Z',
                  },
                ],
              }),
              { status: 200 }
            )
          );
        })
      );
      await controller.dismissCard('msg_w');
      vi.stubGlobal('fetch', prevFetch);
      expect(audio.flushedMinGenerations).toContain(2);
      expect(controller.getState().playbackActive).toBe(false);
      expect(controller.getState().catchupRecap).toBeNull();
      expect(controller.getState().replyCards.map((c) => c.message_id)).toEqual(['msg_p', 'msg_b']);

      // Server-side access-loss interruption (interrupted with empty text) also clears stale recap.
      sendMsg(sock, {
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_recap_acl',
        stream_id: 2,
        generation: 3,
        kind: 'catchup_recap',
        message_ids: ['msg_p', 'msg_b'],
        audio: defaultAudioFormat(),
        total_frames: 2,
        start_seq: 0,
      });
      sendMsg(sock, {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_acl_1',
        seq: 2,
        text: 'Mint for the patio and thyme for the border.',
        final: true,
        recap_id: 'recap_acl',
        recap_status: 'playing',
        message_ids: ['msg_p', 'msg_b'],
      });
      sendMsg(sock, {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_acl_2',
        seq: 3,
        text: '',
        final: true,
        interrupted: true,
        recap_id: 'recap_acl',
        recap_status: 'interrupted',
      });
      expect(controller.getState().catchupRecap).toBeNull();
      expect(controller.getState().playbackActive).toBe(false);
      controller.destroyForTests();
    });

    it('handles count_only fallback with audioSuppressed=true and no Summarized outcome', async () => {
      const { sock, controller, connectP } = setupConnected();
      await connectP;
      sendGardenCards(sock);

      sendMsg(sock, {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_cnt_1',
        seq: 1,
        text: 'You have 3 replies waiting from garden planner in the yard project. Select a reply to play it.',
        final: true,
        recap_id: 'recap_cnt',
        recap_status: 'count_only',
        message_ids: ['msg_w', 'msg_p', 'msg_b'],
      });

      const st = controller.getState();
      expect(st.catchupRecap).toEqual({
        recapId: 'recap_cnt',
        messageIds: ['msg_w', 'msg_p', 'msg_b'],
        text: 'You have 3 replies waiting from garden planner in the yard project. Select a reply to play it.',
        status: 'count_only',
        audioSuppressed: true,
        epoch: 1,
      });
      expect(st.replyCards.every((c) => c.recap_outcome === undefined)).toBe(true);
      expect(
        controller.confirmCatchupRecapPresented({
          epoch: 1,
          recapId: 'recap_cnt',
          playbackId: '',
          generation: 0,
          renderedText:
            'You have 3 replies waiting from garden planner in the yard project. Select a reply to play it.',
        })
      ).toBe(false);
      const sentRecapPresented = sock.sent
        .filter((m): m is string => typeof m === 'string')
        .map((s) => JSON.parse(s) as { type: string })
        .filter((m) => m.type === 'recap.presented');
      expect(sentRecapPresented).toHaveLength(0);
      controller.destroyForTests();
    });

    it('drops out-of-order late playing and completed captions after source dismiss, Stop, or Hide', async () => {
      const { sock, controller, connectP } = setupConnected();
      await connectP;
      sendGardenCards(sock);

      // 1. Dismiss a source during playing -> late playing & completed captions for that recap_id stay dropped.
      sendMsg(sock, {
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_recap_late_1',
        stream_id: 1,
        generation: 1,
        kind: 'catchup_recap',
        message_ids: ['msg_w', 'msg_p', 'msg_b'],
        audio: defaultAudioFormat(),
        total_frames: 4,
        start_seq: 0,
      });
      sendMsg(sock, {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_late_1',
        seq: 1,
        text: 'The garden planner picked basil for the window, mint for the patio, and thyme for the border.',
        final: true,
        recap_id: 'recap_late_dismiss',
        recap_status: 'playing',
        message_ids: ['msg_w', 'msg_p', 'msg_b'],
      });
      const prevFetchLate = globalThis.fetch;
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL) => {
          const url =
            typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
          if (url.includes('/ack')) {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  id: 'rep_w',
                  message_id: 'msg_w',
                  state: 'acknowledged',
                  outcome: 'dismissed',
                  revision: 2,
                }),
                { status: 200 }
              )
            );
          }
          return Promise.resolve(
            new Response(
              JSON.stringify({
                revision: 1,
                total_pending_count: 3,
                replies: [
                  {
                    id: 'rep_w',
                    messageId: 'msg_w',
                    senderAgentSlug: 'garden-planner',
                    body: 'W',
                    state: 'pending',
                    createdAt: '2026-06-01T10:00:00Z',
                  },
                ],
              }),
              { status: 200 }
            )
          );
        })
      );
      await controller.dismissCard('msg_w');
      vi.stubGlobal('fetch', prevFetchLate);
      expect(controller.getState().catchupRecap).toBeNull();

      // Deliver late in-flight playing and completed captions for the dismissed recap_id (and a new id intersecting dismissed msg_w).
      sendMsg(sock, {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_late_2',
        seq: 2,
        text: 'The garden planner picked basil for the window, mint for the patio, and thyme for the border.',
        final: true,
        recap_id: 'recap_late_dismiss',
        recap_status: 'playing',
        message_ids: ['msg_w', 'msg_p', 'msg_b'],
      });
      sendMsg(sock, {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_late_3',
        seq: 3,
        text: 'The garden planner picked basil for the window, mint for the patio, and thyme for the border.',
        final: true,
        recap_id: 'recap_late_dismiss',
        recap_status: 'completed',
        message_ids: ['msg_w', 'msg_p', 'msg_b'],
      });
      sendMsg(sock, {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_late_3b',
        seq: 4,
        text: 'Stale combined text referencing dismissed basil.',
        final: true,
        recap_id: 'recap_late_other_intersect',
        recap_status: 'completed',
        message_ids: ['msg_w', 'msg_p'],
      });
      expect(controller.getState().catchupRecap).toBeNull();
      expect(controller.getState().replyCards.every((c) => c.recap_outcome === undefined)).toBe(
        true
      );

      // 2. Press Stop -> late playing & completed captions for the same recap_id leave status Stopped with zero Summarized badges.
      sendMsg(sock, {
        v: 1,
        type: 'playback.start',
        epoch: 1,
        playback_id: 'pb_recap_late_2',
        stream_id: 2,
        generation: 3,
        kind: 'catchup_recap',
        message_ids: ['msg_p', 'msg_b'],
        audio: defaultAudioFormat(),
        total_frames: 4,
        start_seq: 0,
      });
      sendMsg(sock, {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_late_4',
        seq: 5,
        text: 'Mint for the patio and thyme for the border.',
        final: true,
        recap_id: 'recap_late_stop',
        recap_status: 'playing',
        message_ids: ['msg_p', 'msg_b'],
      });
      controller.stopCatchupRecap();
      expect(controller.getState().catchupRecap?.status).toBe('stopped');

      sendMsg(sock, {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_late_5',
        seq: 6,
        text: 'Mint for the patio and thyme for the border.',
        final: true,
        recap_id: 'recap_late_stop',
        recap_status: 'playing',
        message_ids: ['msg_p', 'msg_b'],
      });
      sendMsg(sock, {
        v: 1,
        type: 'caption.update',
        epoch: 1,
        speaker: 'assistant',
        span_id: 'cap_late_6',
        seq: 7,
        text: 'Mint for the patio and thyme for the border.',
        final: true,
        recap_id: 'recap_late_stop',
        recap_status: 'completed',
        message_ids: ['msg_p', 'msg_b'],
      });
      expect(controller.getState().catchupRecap?.status).toBe('stopped');
      expect(controller.getState().replyCards.every((c) => c.recap_outcome === undefined)).toBe(
        true
      );

      // 3. Press Hide -> late playing, stopped, and completed captions stay hidden/absent.
      controller.hideCatchupRecap();
      expect(controller.getState().catchupRecap).toBeNull();
      for (const lateStatus of ['playing', 'stopped', 'completed'] as const) {
        sendMsg(sock, {
          v: 1,
          type: 'caption.update',
          epoch: 1,
          speaker: 'assistant',
          span_id: `cap_late_hide_${lateStatus}`,
          seq: 8,
          text: 'Mint for the patio and thyme for the border.',
          final: true,
          recap_id: 'recap_late_stop',
          recap_status: lateStatus,
          message_ids: ['msg_p', 'msg_b'],
        });
      }
      expect(controller.getState().catchupRecap).toBeNull();
      expect(controller.getState().replyCards.every((c) => c.recap_outcome === undefined)).toBe(
        true
      );
      controller.destroyForTests();
    });
  });

  describe('personal voice memory (ptone/scion#12551)', () => {
    it('negotiates scion.voice.v1.ext with capabilities: ["memory"] when memoryEnabled() is true', async () => {
      const { controller, sockets } = createHarness({
        memoryEnabled: () => true,
      });
      await controller.connect();
      expect(sockets[0].protocols[0]).toBe('scion.voice.v1.ext');
      expect(sockets[0].protocols).not.toContain('scion.voice.v1.memory');
      const hello = JSON.parse(sockets[0].sent[0] as string) as { capabilities?: string[] };
      expect(hello.capabilities).toContain('memory');
    });

    it('MANDATORY #1: never falls back to manual Profile save on 409 proposal_invalidated and shows exact expiry copy', async () => {
      const fetchMock = vi.fn().mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            error: {
              code: 'proposal_invalidated',
              message: 'This preview expired. Ask Voice to remember it again.',
            },
          }),
          { status: 409, headers: { 'Content-Type': 'application/json' } }
        )
      );
      vi.stubGlobal('fetch', fetchMock);

      const { controller, sockets } = createHarness({ memoryEnabled: () => true });
      await controller.connect();

      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'memory.proposal',
          epoch: 1,
          utterance_id: 'utt_mem_1',
          proposal_id: 'prop-cross-hub',
          proposal_memory_version: 3,
          kind: 'alias',
          key: 'release team',
          value: 'Atlas',
          display_text: 'By release team I mean Atlas',
          scope: 'global',
          at_limit: false,
        })
      );

      await controller.saveMemoryProposal('prop-cross-hub');

      // Assert zero fallback writes: fetch called exactly ONCE with proposal_id
      expect(fetchMock).toHaveBeenCalledTimes(1);
      const [, init] = fetchMock.mock.calls[0] as [string, RequestInit];
      const sentBody = JSON.parse(init.body as string) as Record<string, unknown>;
      expect(sentBody.proposal_id).toBe('prop-cross-hub');
      expect(sentBody.proposal_memory_version).toBe(3);

      const proposalView = controller.getState().memoryProposals[0];
      expect(proposalView.status).toBe('expired');
      expect(proposalView.statusMessage).toBe(
        'This preview expired. Ask Voice to remember it again.'
      );

      vi.unstubAllGlobals();
    });

    it('MANDATORY #2: discards late Retry memory response when Pause wins (higher version or paused at equal version)', async () => {
      const { controller, sockets } = createHarness({ memoryEnabled: () => true });
      await controller.connect();

      // Start in degraded_slow at version 4
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'memory.status',
          epoch: 1,
          state: 'degraded_slow',
          memory_version: 4,
          loaded_count: 0,
          saved_count: 2,
        })
      );
      expect(controller.getState().memoryStatus?.state).toBe('degraded_slow');

      // User clicks Retry memory (in-flight)
      controller.retryMemory();
      expect(controller.getState().memoryStatus?.retrying).toBe(true);
      const sentRetry = sockets[0].sent
        .filter((m): m is string => typeof m === 'string')
        .map((m) => JSON.parse(m) as { type: string; action?: string })
        .find((m) => m.type === 'card.action' && m.action === 'retry_memory');
      expect(sentRetry).toBeDefined();

      // Pause wins at version 5 while Retry is in flight
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'memory.status',
          epoch: 1,
          state: 'paused',
          memory_version: 5,
          loaded_count: 0,
          saved_count: 2,
        })
      );
      expect(controller.getState().memoryStatus?.state).toBe('paused');
      expect(controller.getState().memoryStatus?.retrying).toBe(false);

      // Late Retry response arrives with stale version 4 -> discarded!
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'memory.status',
          epoch: 1,
          state: 'active',
          memory_version: 4,
          loaded_count: 2,
          saved_count: 2,
        })
      );
      expect(controller.getState().memoryStatus?.state).toBe('paused');

      // Late Retry response arrives at equal version 5 -> Pause still wins!
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'memory.status',
          epoch: 1,
          state: 'active',
          memory_version: 5,
          loaded_count: 2,
          saved_count: 2,
        })
      );
      expect(controller.getState().memoryStatus?.state).toBe('paused');
    });

    it('cancels memory proposal with zero REST writes and supports limit replacement with same proposal_id', async () => {
      const fetchMock = vi.fn();
      vi.stubGlobal('fetch', fetchMock);

      const { controller, sockets } = createHarness({ memoryEnabled: () => true });
      await controller.connect();

      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'memory.proposal',
          epoch: 1,
          proposal_id: 'prop-cancel',
          proposal_memory_version: 1,
          kind: 'alias',
          key: 'ops',
          value: 'Nova',
          display_text: 'By ops I mean Nova',
          scope: 'global',
          at_limit: false,
        })
      );
      controller.cancelMemoryProposal('prop-cancel');
      expect(fetchMock).not.toHaveBeenCalled();
      expect(controller.getState().memoryProposals[0].status).toBe('canceled');
      expect(controller.getState().memoryProposals[0].statusMessage).toBe('Not saved — canceled.');

      // Limit replacement preserves the same proposal_id
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'memory.proposal',
          epoch: 1,
          proposal_id: 'prop-limit',
          proposal_memory_version: 2,
          kind: 'alias',
          key: 'release team',
          value: 'Atlas',
          display_text: 'By release team I mean Atlas',
          scope: 'project',
          project_id: 'proj-1',
          project_label: 'Alpha',
          at_limit: true,
        })
      );
      controller.setMemoryProposalScope('prop-limit', 'global');

      fetchMock.mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            error: { code: 'memory_limit_reached', message: 'Limit reached' },
            limit: 20,
            entries: [
              {
                id: 'old-1',
                scope: 'global',
                scope_label: 'Global',
                kind: 'alias',
                key: 'old',
                value: 'OldVal',
                display_text: 'old',
                ref_kind: 'none',
                source_kind: 'web_manual',
                pinned: false,
                revision: 2,
                access_status: 'active',
                created_at: '2026-12-22T00:00:00Z',
                updated_at: '2026-12-22T00:00:00Z',
              },
            ],
          }),
          { status: 409, headers: { 'Content-Type': 'application/json' } }
        )
      );
      await controller.saveMemoryProposal('prop-limit');
      expect(controller.getState().memoryProposals[0].limitCandidates).toHaveLength(1);

      fetchMock.mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            entry: { id: 'new-1', revision: 1 },
            memory_version: 3,
          }),
          { status: 201, headers: { 'Content-Type': 'application/json' } }
        )
      );
      await controller.saveMemoryProposal('prop-limit', { id: 'old-1', revision: 2 });

      const secondBody = JSON.parse(
        (fetchMock.mock.calls[1][1] as RequestInit).body as string
      ) as Record<string, unknown>;
      expect(secondBody.proposal_id).toBe('prop-limit');
      expect(secondBody.scope).toBe('global');
      expect(secondBody.project_id).toBeUndefined();
      expect(secondBody.replace_entry_id).toBe('old-1');
      expect(secondBody.replace_revision).toBe(2);
      expect(controller.getState().memoryProposals[0].status).toBe('saved');
      expect(controller.getState().memoryAnnouncement).toBe('Saved to personal memory.');

      vi.unstubAllGlobals();
    });

    it('invalidates visible Used memory chips on content-free SSE forgotten event even with no open WS session while preserving dated sources', async () => {
      const { controller, sockets } = createHarness({ memoryEnabled: () => true });
      await controller.connect();

      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'answer.source',
          epoch: 1,
          utterance_id: 'utt_sse_1',
          state: 'verified',
          answer_kind: 'recall',
          as_of: '2026-12-22T14:15:00Z',
          sources: [
            {
              ref: 's1',
              kind: 'reply',
              label: 'Atlas · Alpha',
              agent: 'Atlas',
              project: 'Alpha',
              recorded_at: '2026-12-22T14:10:00Z',
            },
          ],
          memory_used: [
            {
              entry_id: 'e1',
              kind: 'alias',
              key: 'release team',
              value: 'Atlas',
              scope: 'global',
              scope_label: 'Global',
              display_label: 'release team → Atlas',
            },
          ],
        })
      );

      // Close the WS session so no WS connection is open when SSE arrives.
      sockets[0].close(1000, 'normal');
      expect(controller.getState().connectionState).toBe('disconnected');

      // Content-free Hub VoiceMemoryEvent carries {user_id, memory_version, reason} with no entry_id.
      stateManager.dispatchEvent(
        new CustomEvent('voice-memory-updated', {
          detail: { data: { user_id: 'u-1', memory_version: 5, reason: 'forgotten' } },
        })
      );

      const turn = controller
        .getState()
        .feedItems.find((i) => i.kind === 'standalone_turn' && i.utteranceId === 'utt_sse_1');
      expect(turn?.kind).toBe('standalone_turn');
      if (turn?.kind === 'standalone_turn') {
        expect(turn.memoryUsed).toHaveLength(1);
        expect(turn.memoryUsed?.[0].ref.entry_id).toBe('e1');
        expect(turn.memoryUsed?.[0].invalidated).toBe(true);
        // Dated reply source remains intact.
        expect(turn.answer?.message.sources).toHaveLength(1);
        expect(turn.answer?.message.sources?.[0].agent).toBe('Atlas');
      }
    });

    it('ignores stale out-of-order SSE paused event when active memory_version is newer', async () => {
      const { controller, sockets } = createHarness({ memoryEnabled: () => true });
      await controller.connect();

      // Paused at version 4, then resumed/active at version 5.
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'memory.status',
          epoch: 1,
          state: 'paused',
          memory_version: 4,
          loaded_count: 0,
          saved_count: 2,
        })
      );
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'memory.status',
          epoch: 1,
          state: 'active',
          memory_version: 5,
          loaded_count: 2,
          saved_count: 2,
        })
      );
      expect(controller.getState().memoryStatus?.state).toBe('active');

      // Late SSE paused event from version 4 must be ignored.
      stateManager.dispatchEvent(
        new CustomEvent('voice-memory-updated', {
          detail: { data: { user_id: 'u-1', memory_version: 4, reason: 'paused' } },
        })
      );
      expect(controller.getState().memoryStatus?.state).toBe('active');
      expect(controller.getState().memoryStatus?.memoryVersion).toBe(5);
    });
  });

  describe('direct answers, stale lookup interruption & disconnected-before-render (ptone/scion#12460)', () => {
    it('advertises direct_answers in session.hello and tracks directAnswersNegotiated', async () => {
      const { controller, sockets } = createHarness();
      await controller.connect();
      const hello = JSON.parse(sockets[0].sent[0] as string) as { capabilities?: string[] };
      expect(hello.capabilities).toContain('direct_answers');
      expect(hello.capabilities!.length).toBeLessThanOrEqual(24);

      // Default harness session.ready does not echo direct_answers.
      expect(controller.getState().directAnswersNegotiated).toBe(false);

      // Re-emit session.ready with direct_answers granted (same-session epoch advancement).
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'session.ready',
          session_id: 'vs_sim_1',
          epoch: 2,
          audio: defaultAudioFormat(),
          credit_window_frames: 12,
          idle_timeout_ms: 60000,
          pending_count: 0,
          reconciled: true,
          capabilities: ['spoken_confirm_v1', 'direct_answers'],
        })
      );
      expect(controller.getState().directAnswersNegotiated).toBe(true);
    });

    it('preserves outcome_kind across interrupted caption updates', async () => {
      const { controller, sockets } = createHarness();
      await controller.connect();

      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'caption.update',
          epoch: 1,
          speaker: 'assistant',
          span_id: 'sp_int',
          seq: 1,
          text: 'An hour and a half.',
          final: false,
          playback_id: 'pb_int',
          utterance_id: 'utt_int',
          outcome_kind: 'direct_answer',
        })
      );
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'caption.update',
          epoch: 1,
          speaker: 'assistant',
          span_id: 'sp_int',
          seq: 2,
          text: 'An hour and a half.',
          final: true,
          interrupted: true,
          playback_id: 'pb_int',
          utterance_id: 'utt_int',
        })
      );

      const cap = controller.getState().captions.find((c) => c.spanId === 'sp_int');
      expect(cap?.interrupted).toBe(true);
      expect(cap?.outcomeKind).toBe('direct_answer');
    });

    it('clears in-flight project lookup on interruption and ignores stale late answer.source', async () => {
      vi.useFakeTimers();
      try {
        const { controller, sockets } = createHarness();
        await controller.connect();

        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'answer.source',
            epoch: 1,
            utterance_id: 'utt_proj_stale',
            state: 'checking',
            answer_kind: 'projects',
          })
        );
        vi.advanceTimersByTime(450);

        const before = controller
          .getState()
          .feedItems.find(
            (i) => i.kind === 'standalone_turn' && i.utteranceId === 'utt_proj_stale'
          );
        expect(before?.kind === 'standalone_turn' && before.answer?.checkingVisible).toBe(true);

        // User stops/interrupts while lookup is in flight.
        controller.micOff();
        const afterStop = controller
          .getState()
          .feedItems.find(
            (i) => i.kind === 'standalone_turn' && i.utteranceId === 'utt_proj_stale'
          );
        expect(afterStop).toBeUndefined();

        // Late terminal response for the superseded lookup is discarded cleanly.
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'answer.source',
            epoch: 1,
            utterance_id: 'utt_proj_stale',
            state: 'verified',
            answer_kind: 'projects',
            as_of: '2026-12-22T22:12:00Z',
            sources: [{ ref: 'h1', kind: 'hub', label: 'Hub' }],
          })
        );
        const afterLate = controller
          .getState()
          .feedItems.find(
            (i) => i.kind === 'standalone_turn' && i.utteranceId === 'utt_proj_stale'
          );
        expect(afterLate).toBeUndefined();
      } finally {
        vi.useRealTimers();
      }
    });
  });

  describe('inbox figures withdrawal', () => {
    const groups = [
      'decisions',
      'reviews_to_address',
      'reviews_requested',
      'agent_questions',
      'agent_secrets',
      'pending_secrets',
      'agent_commands',
      'unread_conversations',
    ].map((id) => ({ id, state: 'ok', count: id === 'decisions' ? 2 : 0, capped: false }));

    it('drops the stored figures but keeps the turn once the card was cleared', async () => {
      const { controller, sockets } = createHarness();
      await controller.connect();
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'answer.source',
          epoch: 1,
          utterance_id: 'utt_inbox',
          state: 'verified',
          answer_kind: 'inbox',
          as_of: '2026-12-24T22:14:03Z',
          sources: [
            { ref: 'i', kind: 'hub', label: 'Scion Inbox', recorded_at: '2026-12-24T22:14:03Z' },
          ],
          inbox: {
            generated_at: '2026-12-24T22:14:03Z',
            partial: false,
            complete: true,
            total: 2,
            total_capped: false,
            href: '/profile/inbox',
            groups,
          },
        })
      );
      const find = (): { inbox?: unknown; answer_kind?: string } | undefined => {
        const item = controller
          .getState()
          .feedItems.find((i) => i.kind === 'standalone_turn' && i.utteranceId === 'utt_inbox');
        return item?.kind === 'standalone_turn' ? item.answer?.message : undefined;
      };
      expect(find()?.inbox).toBeDefined();
      controller.withdrawInboxFigures('utt_inbox');
      expect(find()?.inbox).toBeUndefined();
      expect(find()?.answer_kind).toBe('inbox');
      controller.withdrawInboxFigures('missing');
    });
  });

  describe('reply lists: silence, bulk dismiss, clear played, and cross-tab sync (ptone/scion#12643)', () => {
    it('stops audio locally in 0ms on silenceAudioOnly without triggering bulk dismiss on reconnect', async () => {
      const audio = new FakeAudioEngine();
      const sockets: MockSocket[] = [];
      const controller = new VoiceController({
        audioEngine: audio,
        wsOptions: {
          wsFactory: () => {
            const s = new MockSocket();
            sockets.push(s);
            queueMicrotask(() => s.completeHandshake(1, 'vs_rl_1', ['reply_state_v1']));
            return s as unknown as WebSocket;
          },
        },
        autoTurnsEnabled: () => false,
      });
      await controller.connect();

      // Completed card being replayed.
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'reply.card',
          epoch: 1,
          message_id: 'm_played',
          sender: 'builder',
          project: 'demo',
          summary: 'Already played.',
          arrival_seq: 1,
          playback_state: 'completed',
          revision: 5,
        })
      );
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'playback.start',
          epoch: 1,
          playback_id: 'pb_replay_1',
          stream_id: 1,
          generation: 1,
          kind: 'reply',
          message_ids: ['m_played'],
          audio: defaultAudioFormat(),
          start_seq: 0,
        })
      );
      expect(controller.getState().playbackActive).toBe(true);
      expect(controller.getState().activeReplayOnly).toBe(true);

      controller.silenceAudioOnly();
      expect(audio.flushedMinGenerations).toContain(2);
      expect(controller.getState().playbackActive).toBe(false);
      // Stays in Previously played with interrupted replay state.
      expect(controller.getState().previouslyPlayedItems.map((e) => e.card.message_id)).toEqual([
        'm_played',
      ]);
      expect(controller.getState().cardPlayStates['m_played']?.phase).toBe('interrupted');
      expect(controller.getState().bulkDismissState.retryScope).toBeNull();
      const silenceSent = sockets[0].sent
        .filter((s): s is string => typeof s === 'string')
        .map((s) => JSON.parse(s) as { type: string; scope?: string })
        .filter((m) => m.type === 'session.silence');
      expect(silenceSent).toEqual([
        { v: 1, type: 'session.silence', epoch: 1, scope: 'audio_only' },
      ]);
      controller.destroyForTests();
    });

    it('handles partial bulk-dismiss failure and retries ONLY unresolved original scope', async () => {
      const audio = new FakeAudioEngine();
      const sockets: MockSocket[] = [];
      const controller = new VoiceController({
        audioEngine: audio,
        wsOptions: {
          wsFactory: () => {
            const s = new MockSocket();
            sockets.push(s);
            queueMicrotask(() => s.completeHandshake(1, 'vs_rl_2', ['reply_state_v1']));
            return s as unknown as WebSocket;
          },
        },
        autoTurnsEnabled: () => false,
      });

      const bulkBodies: Array<Record<string, unknown>> = [];
      let bulkCall = 0;
      const prevFetch = globalThis.fetch;
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
          const url =
            typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
          if (url.includes('/api/v1/delegate/replies/bulk-dismiss')) {
            bulkCall++;
            bulkBodies.push(
              JSON.parse(typeof init?.body === 'string' ? init.body : '{}') as Record<
                string,
                unknown
              >
            );
            if (bulkCall === 1) {
              return Promise.resolve(
                new Response(
                  JSON.stringify({
                    action_id: 'act-1',
                    revision: 11,
                    dismissed_ids: ['r1', 'r2'],
                    dismissed_message_ids: ['m1', 'm2'],
                    already_completed_ids: [],
                    already_completed_message_ids: [],
                    already_dismissed_ids: [],
                    unconfirmed_ids: ['r3'],
                  }),
                  { status: 200 }
                )
              );
            }
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  action_id: 'act-1',
                  revision: 13,
                  dismissed_ids: ['r3'],
                  dismissed_message_ids: ['m3'],
                  already_completed_ids: [],
                  already_completed_message_ids: [],
                  already_dismissed_ids: [],
                  unconfirmed_ids: [],
                }),
                { status: 200 }
              )
            );
          }
          return Promise.resolve(
            new Response(
              JSON.stringify({
                delegateId: 'del-1',
                revision: 10,
                total_pending_count: 3,
                replies: [
                  {
                    id: 'r1',
                    messageId: 'm1',
                    senderAgentSlug: 'a1',
                    body: 'One',
                    state: 'pending',
                    createdAt: '2026-06-01T10:00:00Z',
                    created_revision: 8,
                  },
                  {
                    id: 'r2',
                    messageId: 'm2',
                    senderAgentSlug: 'a2',
                    body: 'Two',
                    state: 'pending',
                    createdAt: '2026-06-01T10:01:00Z',
                    created_revision: 9,
                  },
                  {
                    id: 'r3',
                    messageId: 'm3',
                    senderAgentSlug: 'a3',
                    body: 'Three',
                    state: 'pending',
                    createdAt: '2026-06-01T10:02:00Z',
                    created_revision: 10,
                  },
                ],
              }),
              { status: 200 }
            )
          );
        })
      );

      await controller.hydratePendingReplies();
      await controller.connect();
      await controller.silenceAndDismissAllPending();

      expect(bulkBodies[0]).toMatchObject({
        mode: 'snapshot',
        as_of_revision: 10,
        known_reply_ids: ['r1', 'r2', 'r3'],
      });
      expect(controller.getState().pendingItems.map((e) => e.card.message_id)).toEqual(['m3']);
      expect(controller.getState().bulkDismissState.statusMessage).toBe(
        'Audio stopped. 2 dismissed. 1 dismissal unconfirmed.'
      );
      expect(controller.getState().bulkDismissState.canRetry).toBe(true);

      // Fresh arrival m4 arrives before retry.
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'reply.card',
          epoch: 1,
          message_id: 'm4',
          sender: 'a4',
          project: 'demo',
          summary: 'Fresh arrival',
          arrival_seq: 10,
          playback_state: 'pending',
          revision: 12,
          created_revision: 12,
        })
      );

      await controller.retryBulkDismiss();
      vi.stubGlobal('fetch', prevFetch);

      // Retry submitted ONLY the unconfirmed original scope ['r3'], protecting fresh m4!
      expect(bulkBodies[1]).toMatchObject({
        mode: 'explicit_ids',
        reply_ids: ['r3'],
      });
      expect(controller.getState().pendingItems.map((e) => e.card.message_id)).toEqual(['m4']);
      expect(controller.getState().bulkDismissState.statusMessage).toBeNull();
      controller.destroyForTests();
    });

    it('clears played replies independently without touching pending replies', async () => {
      const controller = new VoiceController({
        audioEngine: new FakeAudioEngine(),
        wsOptions: { wsFactory: () => new MockSocket() as unknown as WebSocket },
        autoTurnsEnabled: () => false,
      });

      const prevFetch = globalThis.fetch;
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL) => {
          const url =
            typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
          if (url.includes('/clear-played')) {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  action_id: 'cp-1',
                  revision: 21,
                  cleared_ids: ['r_p1'],
                  cleared_message_ids: ['m_p1'],
                  unconfirmed_ids: [],
                }),
                { status: 200 }
              )
            );
          }
          if (url.includes('/interactions')) {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  delegateId: 'del-1',
                  revision: 20,
                  dispatches: [],
                  completedReplies: [
                    {
                      id: 'r_p1',
                      messageId: 'm_p1',
                      senderAgentSlug: 'builder',
                      body: 'Done',
                      state: 'acknowledged',
                      ackReason: 'completed',
                      createdAt: '2026-06-01T10:00:00Z',
                      first_completed_at: '2026-06-01T10:01:00Z',
                      updated_revision: 19,
                    },
                  ],
                }),
                { status: 200 }
              )
            );
          }
          return Promise.resolve(
            new Response(
              JSON.stringify({
                delegateId: 'del-1',
                revision: 20,
                total_pending_count: 1,
                replies: [
                  {
                    id: 'r_u1',
                    messageId: 'm_u1',
                    senderAgentSlug: 'qa',
                    body: 'Still pending',
                    state: 'pending',
                    createdAt: '2026-06-01T10:02:00Z',
                    created_revision: 20,
                  },
                ],
              }),
              { status: 200 }
            )
          );
        })
      );

      await controller.hydratePendingReplies();
      await controller.hydrateInteractionHistory();
      expect(controller.getState().pendingItems).toHaveLength(1);
      expect(controller.getState().previouslyPlayedItems).toHaveLength(1);

      await controller.clearPlayed();
      vi.stubGlobal('fetch', prevFetch);

      expect(controller.getState().previouslyPlayedItems).toHaveLength(0);
      expect(controller.getState().pendingItems.map((e) => e.card.message_id)).toEqual(['m_u1']);
      expect(controller.getState().maxSeenRevision).toBe(21);
      controller.destroyForTests();
    });

    it('chunks clearPlayed known_reply_ids into batches of at most 200 for 201 played cards', async () => {
      const controller = new VoiceController({
        audioEngine: new FakeAudioEngine(),
        wsOptions: { wsFactory: () => new MockSocket() as unknown as WebSocket },
        autoTurnsEnabled: () => false,
      });

      const completed201 = Array.from({ length: 201 }, (_, idx) => ({
        id: `r-played-${idx + 1}`,
        messageId: `m-played-${idx + 1}`,
        senderAgentSlug: 'builder',
        body: `Done ${idx + 1}`,
        state: 'acknowledged' as const,
        ackReason: 'completed' as const,
        createdAt: '2026-06-01T10:00:00Z',
        first_completed_at: '2026-06-01T10:01:00Z',
        updated_revision: 50,
      }));

      const clearBodies: Array<{ known_reply_ids?: string[] }> = [];
      let rev = 50;
      const prevFetch = globalThis.fetch;
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
          const url =
            typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
          if (url.includes('/clear-played')) {
            const body = JSON.parse(typeof init?.body === 'string' ? init.body : '{}') as {
              known_reply_ids?: string[];
            };
            clearBodies.push(body);
            const ids = body.known_reply_ids ?? [];
            rev++;
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  action_id: 'cp-batch',
                  revision: rev,
                  cleared_ids: ids,
                  cleared_message_ids: ids.map((id) => id.replace('r-played-', 'm-played-')),
                  unconfirmed_ids: [],
                }),
                { status: 200 }
              )
            );
          }
          return Promise.resolve(
            new Response(
              JSON.stringify({
                delegateId: 'del-1',
                revision: 50,
                dispatches: [],
                completedReplies: completed201,
              }),
              { status: 200 }
            )
          );
        })
      );

      await controller.hydrateInteractionHistory();
      expect(controller.getState().previouslyPlayedItems).toHaveLength(201);

      await controller.clearPlayed();
      vi.stubGlobal('fetch', prevFetch);

      expect(clearBodies).toHaveLength(2);
      expect(clearBodies[0].known_reply_ids).toHaveLength(200);
      expect(clearBodies[1].known_reply_ids).toHaveLength(1);
      expect(controller.getState().previouslyPlayedItems).toHaveLength(0);
      expect(controller.getState().maxSeenRevision).toBe(52);
      controller.destroyForTests();
    });

    it('guards silenceAndDismissAllPending against concurrent re-entrancy while still flushing local audio', async () => {
      const audio = new FakeAudioEngine();
      const sockets: MockSocket[] = [];
      const controller = new VoiceController({
        audioEngine: audio,
        wsOptions: {
          wsFactory: () => {
            const s = new MockSocket();
            sockets.push(s);
            queueMicrotask(() => s.completeHandshake(1, 'vs_reent', ['reply_state_v1']));
            return s as unknown as WebSocket;
          },
        },
        autoTurnsEnabled: () => false,
      });

      let resolveBulk!: (res: Response) => void;
      const bulkPromise = new Promise<Response>((r) => {
        resolveBulk = r;
      });
      let bulkCalls = 0;
      const prevFetch = globalThis.fetch;
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL) => {
          const url =
            typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
          if (url.includes('/bulk-dismiss')) {
            bulkCalls++;
            return bulkPromise;
          }
          return Promise.resolve(
            new Response(
              JSON.stringify({
                delegateId: 'del-1',
                revision: 5,
                total_pending_count: 1,
                replies: [
                  {
                    id: 'r1',
                    messageId: 'm1',
                    senderAgentSlug: 'a1',
                    body: 'One',
                    state: 'pending',
                    createdAt: '2026-06-01T10:00:00Z',
                    created_revision: 5,
                  },
                ],
              }),
              { status: 200 }
            )
          );
        })
      );

      await controller.hydratePendingReplies();
      await controller.connect();

      const p1 = controller.silenceAndDismissAllPending();
      const firstActionId = controller.getState().bulkDismissState.retryScope?.actionId;
      const flushesBefore = audio.flushedMinGenerations.length;

      // Second concurrent call still flushes local audio immediately, but does not overwrite scope or issue a second POST.
      await controller.silenceAndDismissAllPending();
      expect(audio.flushedMinGenerations.length).toBeGreaterThan(flushesBefore);
      expect(bulkCalls).toBe(1);
      expect(controller.getState().bulkDismissState.retryScope?.actionId).toBe(firstActionId);

      resolveBulk(
        new Response(
          JSON.stringify({
            action_id: firstActionId,
            revision: 6,
            dismissed_ids: ['r1'],
            dismissed_message_ids: ['m1'],
            already_completed_ids: [],
            already_completed_message_ids: [],
            already_dismissed_ids: [],
            unconfirmed_ids: [],
          }),
          { status: 200 }
        )
      );
      await p1;
      vi.stubGlobal('fetch', prevFetch);
      expect(controller.getState().pendingItems).toHaveLength(0);
      controller.destroyForTests();
    });

    it('handles single dismiss already_completed, HTTP failure revert, and WS ack_failed without closing WS', async () => {
      const audio = new FakeAudioEngine();
      const sockets: MockSocket[] = [];
      const controller = new VoiceController({
        audioEngine: audio,
        wsOptions: {
          wsFactory: () => {
            const s = new MockSocket();
            sockets.push(s);
            queueMicrotask(() => s.completeHandshake(1, 'vs_ack_edge', ['reply_state_v1']));
            return s as unknown as WebSocket;
          },
        },
        autoTurnsEnabled: () => false,
      });

      const prevFetch = globalThis.fetch;
      let ackMode: 'already_completed' | 'fail' = 'already_completed';
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL) => {
          const url =
            typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
          if (url.includes('/ack')) {
            if (ackMode === 'fail') {
              return Promise.resolve(new Response('{}', { status: 500 }));
            }
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  id: 'r1',
                  message_id: 'm1',
                  state: 'acknowledged',
                  outcome: 'already_completed',
                  first_completed_at: '2026-06-01T10:05:00Z',
                  revision: 11,
                }),
                { status: 200 }
              )
            );
          }
          return Promise.resolve(
            new Response(
              JSON.stringify({
                delegateId: 'del-1',
                revision: 10,
                total_pending_count: 2,
                replies: [
                  {
                    id: 'r1',
                    messageId: 'm1',
                    senderAgentSlug: 'a1',
                    body: 'One',
                    state: 'pending',
                    createdAt: '2026-06-01T10:00:00Z',
                    created_revision: 9,
                  },
                  {
                    id: 'r2',
                    messageId: 'm2',
                    senderAgentSlug: 'a2',
                    body: 'Two',
                    state: 'pending',
                    createdAt: '2026-06-01T10:01:00Z',
                    created_revision: 10,
                  },
                ],
              }),
              { status: 200 }
            )
          );
        })
      );

      await controller.hydratePendingReplies();
      await controller.connect();

      // 1. already_completed moves m1 to Previously played instead of removing it.
      await controller.dismissCard('m1');
      expect(controller.getState().pendingItems.map((e) => e.card.message_id)).toEqual(['m2']);
      expect(controller.getState().previouslyPlayedItems.map((e) => e.card.message_id)).toEqual([
        'm1',
      ]);
      expect(controller.getState().previouslyPlayedItems[0].firstCompletedAt).toBe(
        '2026-06-01T10:05:00Z'
      );

      // 2. HTTP 500 reverts dismissing state, keeps m2 in Pending, and records inline error.
      ackMode = 'fail';
      await controller.dismissCard('m2');
      vi.stubGlobal('fetch', prevFetch);
      expect(controller.getState().dismissingMessageIds).toEqual([]);
      expect(controller.getState().pendingItems.map((e) => e.card.message_id)).toEqual(['m2']);
      expect(controller.getState().cardDismissErrors['m2']).toContain("Couldn't dismiss");

      // 3. Recoverable WS session.error(ack_failed) surfaces per-card error without closing WS.
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'session.error',
          epoch: 1,
          code: 'ack_failed',
          message: 'persistence error',
          recoverable: true,
          message_id: 'm2',
        })
      );
      expect(controller.getState().connectionState).toBe('connected');
      expect(controller.getState().cardDismissErrors['m2']).toContain(
        "Couldn't save reply dismissal"
      );
      controller.destroyForTests();
    });

    it('reconciles offline bulk-dismiss failure copy and narrows retryScope on hydration excluding fresh arrivals', async () => {
      const controller = new VoiceController({
        audioEngine: new FakeAudioEngine(),
        wsOptions: { wsFactory: () => new MockSocket() as unknown as WebSocket },
        autoTurnsEnabled: () => false,
      });

      const prevFetch = globalThis.fetch;
      let phase: 'initial' | 'offline' | 'reconcile' = 'initial';
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL) => {
          const url =
            typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
          if (url.includes('/bulk-dismiss')) {
            return Promise.reject(new Error('network offline'));
          }
          if (phase === 'initial') {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  delegateId: 'del-1',
                  revision: 10,
                  total_pending_count: 2,
                  replies: [
                    {
                      id: 'r1',
                      messageId: 'm1',
                      senderAgentSlug: 'a1',
                      body: 'One',
                      state: 'pending',
                      createdAt: '2026-06-01T10:00:00Z',
                      created_revision: 9,
                    },
                    {
                      id: 'r2',
                      messageId: 'm2',
                      senderAgentSlug: 'a2',
                      body: 'Two',
                      state: 'pending',
                      createdAt: '2026-06-01T10:01:00Z',
                      created_revision: 10,
                    },
                  ],
                }),
                { status: 200 }
              )
            );
          }
          // Reconcile after reconnect: r1 was dismissed elsewhere, r2 still pending, r3 is a fresh arrival (rev 12 > 10).
          return Promise.resolve(
            new Response(
              JSON.stringify({
                delegateId: 'del-1',
                revision: 12,
                total_pending_count: 2,
                replies: [
                  {
                    id: 'r2',
                    messageId: 'm2',
                    senderAgentSlug: 'a2',
                    body: 'Two',
                    state: 'pending',
                    createdAt: '2026-06-01T10:01:00Z',
                    created_revision: 10,
                  },
                  {
                    id: 'r3',
                    messageId: 'm3',
                    senderAgentSlug: 'a3',
                    body: 'Fresh arrival',
                    state: 'pending',
                    createdAt: '2026-06-01T10:05:00Z',
                    created_revision: 12,
                  },
                ],
              }),
              { status: 200 }
            )
          );
        })
      );

      await controller.hydratePendingReplies();
      phase = 'offline';
      await controller.silenceAndDismissAllPending();

      expect(controller.getState().bulkDismissState.statusMessage).toBe(
        'Audio stopped. Offline — pending items were not dismissed.'
      );
      expect(controller.getState().bulkDismissState.canRetry).toBe(true);
      expect(controller.getState().pendingItems.map((e) => e.card.message_id)).toEqual([
        'm1',
        'm2',
      ]);

      // Re-hydrate on reconnect -> narrows retryScope to explicit_ids: ['r2'] only (excluding fresh r3).
      phase = 'reconcile';
      await controller.hydratePendingReplies();
      vi.stubGlobal('fetch', prevFetch);

      expect(controller.getState().bulkDismissState.unconfirmedCount).toBe(1);
      expect(controller.getState().bulkDismissState.retryScope).toMatchObject({
        mode: 'explicit_ids',
        explicitReplyIds: ['r2'],
      });
      controller.destroyForTests();
    });

    it('converges across tabs via BroadcastChannel and WS reply.state_changed', async () => {
      const listeners = new Set<(ev: MessageEvent) => void>();
      class FakeBroadcastChannel {
        onmessage: ((ev: MessageEvent) => void) | null = null;
        private readonly listener = (ev: MessageEvent) => {
          this.onmessage?.(ev);
        };
        constructor() {
          listeners.add(this.listener);
        }
        postMessage(data: unknown): void {
          for (const l of listeners) {
            l({ data } as MessageEvent);
          }
        }
        close(): void {
          listeners.delete(this.listener);
        }
      }
      const prevBC = globalThis.BroadcastChannel;
      vi.stubGlobal('BroadcastChannel', FakeBroadcastChannel);

      const sockets1: MockSocket[] = [];
      const tab1 = new VoiceController({
        audioEngine: new FakeAudioEngine(),
        wsOptions: {
          wsFactory: () => {
            const s = new MockSocket();
            sockets1.push(s);
            queueMicrotask(() => s.completeHandshake(1, 'vs_bc_1', ['reply_state_v1']));
            return s as unknown as WebSocket;
          },
        },
        autoTurnsEnabled: () => false,
      });
      const tab2 = new VoiceController({
        audioEngine: new FakeAudioEngine(),
        wsOptions: { wsFactory: () => new MockSocket() as unknown as WebSocket },
        autoTurnsEnabled: () => false,
      });

      const prevFetch = globalThis.fetch;
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL) => {
          const url =
            typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
          if (url.includes('/ack')) {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  id: 'r1',
                  message_id: 'm1',
                  state: 'acknowledged',
                  outcome: 'dismissed',
                  revision: 15,
                }),
                { status: 200 }
              )
            );
          }
          return Promise.resolve(
            new Response(
              JSON.stringify({
                delegateId: 'del-shared',
                revision: 14,
                total_pending_count: 2,
                replies: [
                  {
                    id: 'r1',
                    messageId: 'm1',
                    senderAgentSlug: 'a1',
                    body: 'One',
                    state: 'pending',
                    createdAt: '2026-06-01T10:00:00Z',
                    created_revision: 13,
                  },
                  {
                    id: 'r2',
                    messageId: 'm2',
                    senderAgentSlug: 'a2',
                    body: 'Two',
                    state: 'pending',
                    createdAt: '2026-06-01T10:01:00Z',
                    created_revision: 14,
                  },
                ],
              }),
              { status: 200 }
            )
          );
        })
      );

      await tab1.hydratePendingReplies();
      await tab2.hydratePendingReplies();
      await tab1.connect();

      // Tab 1 dismisses m1 -> Tab 2 converges via BroadcastChannel even without WS connected.
      await tab1.dismissCard('m1');
      expect(tab2.getState().pendingItems.map((e) => e.card.message_id)).toEqual(['m2']);
      expect(tab2.getState().maxSeenRevision).toBe(15);

      // Tab 1 receives WS reply.state_changed(completed) for m2 -> moves to Previously played.
      sockets1[0].receive(
        JSON.stringify({
          v: 1,
          type: 'reply.state_changed',
          epoch: 1,
          revision: 16,
          kind: 'completed',
          completed_message_ids: ['m2'],
        })
      );
      expect(tab1.getState().pendingItems).toHaveLength(0);
      expect(tab1.getState().previouslyPlayedItems.map((e) => e.card.message_id)).toEqual(['m2']);

      vi.stubGlobal('fetch', prevFetch);
      vi.stubGlobal('BroadcastChannel', prevBC);
      tab1.destroyForTests();
      tab2.destroyForTests();
    });

    it('degrades gracefully on older Hub without reply_state_v1: advertises capability, never sends session.silence, and ignores unnegotiated WS reply-state additions', async () => {
      const audio = new FakeAudioEngine();
      const sockets: MockSocket[] = [];
      let bulkDismissCalls = 0;
      const prevFetch = globalThis.fetch;
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL) => {
          const url =
            typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
          if (url.includes('/api/v1/delegate/replies/bulk-dismiss')) {
            bulkDismissCalls++;
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  delegate_id: 'del-old',
                  revision: 9,
                  dismissed_ids: ['r_old_1'],
                  dismissed_message_ids: ['m_old_1'],
                  already_dismissed_ids: [],
                  already_completed_ids: [],
                  failed_ids: [],
                }),
                { status: 200, headers: { 'Content-Type': 'application/json' } }
              )
            );
          }
          if (url.includes('/api/v1/delegate/replies')) {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  delegateId: 'del-old',
                  revision: 5,
                  total_pending_count: 1,
                  replies: [
                    {
                      id: 'r_old_1',
                      messageId: 'm_old_1',
                      sender: 'agent-old',
                      projectSlug: 'alpha',
                      body: 'Pending on older hub',
                      createdAt: '2026-12-24T00:00:00Z',
                      created_revision: 5,
                    },
                  ],
                }),
                { status: 200, headers: { 'Content-Type': 'application/json' } }
              )
            );
          }
          return Promise.resolve(new Response('{}', { status: 200 }));
        })
      );

      const controller = new VoiceController({
        audioEngine: audio,
        wsOptions: {
          wsFactory: () => {
            const s = new MockSocket();
            sockets.push(s);
            // Older Hub: omits reply_state_v1 from session.ready.capabilities.
            queueMicrotask(() => s.completeHandshake(1, 'vs_old_hub', ['continuity']));
            return s as unknown as WebSocket;
          },
        },
        autoTurnsEnabled: () => false,
      });

      await controller.hydratePendingReplies();
      await controller.connect();

      const hello = sockets[0].sent
        .filter((m): m is string => typeof m === 'string')
        .map((m) => JSON.parse(m) as { type?: string; capabilities?: string[] })
        .find((m) => m.type === 'session.hello');
      expect(hello?.capabilities).toContain('reply_state_v1');
      expect(controller.getState().replyStateV1Granted).toBe(false);

      // Start playback of m_old_1.
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'reply.card',
          epoch: 1,
          message_id: 'm_old_1',
          sender: 'agent-old',
          project: 'alpha',
          summary: 'Pending on older hub',
          arrival_seq: 1,
          playback_state: 'playing',
          revision: 99,
          created_revision: 98,
        })
      );
      // Unnegotiated reply.card revision fields must not advance maxSeenRevision.
      expect(controller.getState().maxSeenRevision).toBe(5);

      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'playback.start',
          epoch: 1,
          playback_id: 'pb_old_1',
          stream_id: 1,
          generation: 1,
          message_ids: ['m_old_1'],
          kind: 'reply',
          audio: defaultAudioFormat(),
          start_seq: 0,
        })
      );

      // Unnegotiated reply.state_changed and session.error(ack_failed) are ignored.
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'reply.state_changed',
          epoch: 1,
          revision: 120,
          kind: 'dismissed',
          dismissed_message_ids: ['m_old_1'],
        })
      );
      expect(controller.getState().pendingItems.map((e) => e.card.message_id)).toEqual(['m_old_1']);

      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'session.error',
          epoch: 1,
          code: 'ack_failed',
          message: 'ignored',
          recoverable: true,
          message_id: 'm_old_1',
        })
      );
      expect(controller.getState().cardDismissErrors['m_old_1']).toBeUndefined();

      // Silence & dismiss all pending flushes local audio, sends standard session.cancel (NOT session.silence), and completes HTTP bulk-dismiss.
      await controller.silenceAndDismissAllPending();
      const sentTypes = sockets[0].sent
        .filter((m): m is string => typeof m === 'string')
        .map((m) => (JSON.parse(m) as { type?: string }).type);
      expect(sentTypes).not.toContain('session.silence');
      expect(sentTypes).toContain('session.cancel');
      expect(audio.flushedMinGenerations.length).toBeGreaterThan(0);
      expect(bulkDismissCalls).toBe(1);
      expect(controller.getState().pendingItems).toHaveLength(0);

      vi.stubGlobal('fetch', prevFetch);
      controller.destroyForTests();
    });

    it('re-evaluates reply_state_v1 across reconnects when Hub support flips true -> false -> true', async () => {
      const audio = new FakeAudioEngine();
      const sockets: MockSocket[] = [];
      const capsPerConnect: Array<string[] | undefined> = [
        ['reply_state_v1'],
        ['continuity'],
        ['reply_state_v1'],
      ];
      let connectIdx = 0;

      const controller = new VoiceController({
        audioEngine: audio,
        wsOptions: {
          wsFactory: () => {
            const s = new MockSocket();
            sockets.push(s);
            const idx = connectIdx++;
            const caps = capsPerConnect[idx];
            queueMicrotask(() => s.completeHandshake(idx + 1, 'vs_flip', caps));
            return s as unknown as WebSocket;
          },
        },
        autoTurnsEnabled: () => false,
      });

      // Epoch 1: reply_state_v1 granted -> session.silence sent.
      await controller.connect();
      expect(controller.getState().replyStateV1Granted).toBe(true);
      controller.silenceAudioOnly();
      expect(
        sockets[0].sent
          .filter((m): m is string => typeof m === 'string')
          .some((m) => (JSON.parse(m) as { type?: string }).type === 'session.silence')
      ).toBe(true);

      // Drop and reconnect to older Hub (Epoch 2): reply_state_v1 NOT granted.
      sockets[0].drop(1006, 'rolling_downgrade');
      expect(controller.getState().replyStateV1Granted).toBe(false);
      await controller.connect();
      expect(controller.getState().replyStateV1Granted).toBe(false);
      controller.silenceAudioOnly();
      expect(
        sockets[1].sent
          .filter((m): m is string => typeof m === 'string')
          .some((m) => (JSON.parse(m) as { type?: string }).type === 'session.silence')
      ).toBe(false);

      // Drop and reconnect to upgraded Hub (Epoch 3): reply_state_v1 granted again.
      sockets[1].drop(1006, 'rolling_upgrade');
      await controller.connect();
      expect(controller.getState().replyStateV1Granted).toBe(true);
      controller.silenceAudioOnly();
      expect(
        sockets[2].sent
          .filter((m): m is string => typeof m === 'string')
          .some((m) => (JSON.parse(m) as { type?: string }).type === 'session.silence')
      ).toBe(true);

      controller.destroyForTests();
    });

    it('handles mixed pair of tabs (P2 tab with reply_state_v1 + pre-P2 tab without): dismissal stops playback on both while only P2 receives reply.state_changed', async () => {
      const audioP2 = new FakeAudioEngine();
      const audioLegacy = new FakeAudioEngine();
      const socketsP2: MockSocket[] = [];
      const socketsLegacy: MockSocket[] = [];
      const prevFetch = globalThis.fetch;
      vi.stubGlobal(
        'fetch',
        vi.fn((input: RequestInfo | URL) => {
          const url =
            typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
          if (url.includes('/api/v1/delegate/replies/r_mix_1/ack')) {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  id: 'r_mix_1',
                  message_id: 'm_mix_1',
                  state: 'acknowledged',
                  outcome: 'dismissed',
                  revision: 31,
                }),
                { status: 200, headers: { 'Content-Type': 'application/json' } }
              )
            );
          }
          if (url.includes('/api/v1/delegate/replies')) {
            return Promise.resolve(
              new Response(
                JSON.stringify({
                  delegateId: 'del-mix',
                  revision: 30,
                  total_pending_count: 1,
                  replies: [
                    {
                      id: 'r_mix_1',
                      messageId: 'm_mix_1',
                      sender: 'agent-mix',
                      projectSlug: 'alpha',
                      body: 'Mixed tab reply',
                      createdAt: '2026-12-24T00:00:00Z',
                      created_revision: 30,
                    },
                  ],
                }),
                { status: 200, headers: { 'Content-Type': 'application/json' } }
              )
            );
          }
          return Promise.resolve(new Response('{}', { status: 200 }));
        })
      );

      const p2Tab = new VoiceController({
        audioEngine: audioP2,
        wsOptions: {
          wsFactory: () => {
            const s = new MockSocket();
            socketsP2.push(s);
            queueMicrotask(() => s.completeHandshake(1, 'vs_mix_p2', ['reply_state_v1']));
            return s as unknown as WebSocket;
          },
        },
        autoTurnsEnabled: () => false,
      });
      const legacyTab = new VoiceController({
        audioEngine: audioLegacy,
        wsOptions: {
          wsFactory: () => {
            const s = new MockSocket();
            socketsLegacy.push(s);
            queueMicrotask(() => s.completeHandshake(1, 'vs_mix_legacy', ['continuity']));
            return s as unknown as WebSocket;
          },
        },
        autoTurnsEnabled: () => false,
      });

      await p2Tab.hydratePendingReplies();
      await legacyTab.hydratePendingReplies();
      await p2Tab.connect();
      await legacyTab.connect();

      expect(p2Tab.getState().replyStateV1Granted).toBe(true);
      expect(legacyTab.getState().replyStateV1Granted).toBe(false);

      // Both tabs are playing m_mix_1.
      for (const [sock, pbId] of [
        [socketsP2[0], 'pb_mix_p2'],
        [socketsLegacy[0], 'pb_mix_legacy'],
      ] as const) {
        sock.receive(
          JSON.stringify({
            v: 1,
            type: 'playback.start',
            epoch: 1,
            playback_id: pbId,
            stream_id: 1,
            generation: 1,
            message_ids: ['m_mix_1'],
            kind: 'reply',
            audio: defaultAudioFormat(),
            start_seq: 0,
          })
        );
      }
      expect(p2Tab.getState().playbackActive).toBe(true);
      expect(legacyTab.getState().playbackActive).toBe(true);

      // Dismissal happens: Hub cancels playback on BOTH tabs and emits reply.state_changed ONLY to P2 tab.
      socketsP2[0].receive(
        JSON.stringify({
          v: 1,
          type: 'playback.end',
          epoch: 1,
          playback_id: 'pb_mix_p2',
          generation: 1,
          reason: 'cancelled',
        })
      );
      socketsLegacy[0].receive(
        JSON.stringify({
          v: 1,
          type: 'playback.end',
          epoch: 1,
          playback_id: 'pb_mix_legacy',
          generation: 1,
          reason: 'cancelled',
        })
      );
      socketsP2[0].receive(
        JSON.stringify({
          v: 1,
          type: 'reply.state_changed',
          epoch: 1,
          revision: 31,
          kind: 'dismissed',
          dismissed_message_ids: ['m_mix_1'],
        })
      );

      // Playback stops on BOTH tabs; P2 tab removes m_mix_1 via reply.state_changed.
      expect(p2Tab.getState().playbackActive).toBe(false);
      expect(legacyTab.getState().playbackActive).toBe(false);
      expect(p2Tab.getState().pendingItems).toHaveLength(0);
      expect(p2Tab.getState().maxSeenRevision).toBe(31);
      // Pre-P2 tab did not receive reply.state_changed and still never sends session.silence.
      legacyTab.silenceAudioOnly();
      expect(
        socketsLegacy[0].sent
          .filter((m): m is string => typeof m === 'string')
          .some((m) => (JSON.parse(m) as { type?: string }).type === 'session.silence')
      ).toBe(false);

      vi.stubGlobal('fetch', prevFetch);
      p2Tab.destroyForTests();
      legacyTab.destroyForTests();
    });
  });

  describe('changed-session playback worklet reset and attempt isolation', () => {
    it('isolates old node reports when a changed session reuses pb_e1/gen=1 and preserves same-session resume', async () => {
      const nodes: Array<{
        port: {
          onmessage: ((e: MessageEvent) => void) | null;
          postMessage: ReturnType<typeof vi.fn>;
        };
        connect: ReturnType<typeof vi.fn>;
        disconnect: ReturnType<typeof vi.fn>;
      }> = [];
      const contexts: Array<{ state: string; close: ReturnType<typeof vi.fn> }> = [];

      class FakePlaybackNode {
        port = {
          onmessage: null as ((e: MessageEvent) => void) | null,
          postMessage: vi.fn(),
        };
        connect = vi.fn();
        disconnect = vi.fn();
        constructor() {
          nodes.push(this);
        }
      }

      class FakeAudioContext {
        state = 'running';
        destination = {};
        audioWorklet = { addModule: vi.fn().mockResolvedValue(undefined) };
        resume = vi.fn().mockResolvedValue(undefined);
        close = vi.fn().mockImplementation(() => {
          this.state = 'closed';
          return Promise.resolve();
        });
        constructor() {
          contexts.push(this);
        }
      }

      vi.stubGlobal('AudioContext', FakeAudioContext);
      vi.stubGlobal('AudioWorkletNode', FakePlaybackNode);
      try {
        const bridge = new BrowserVoiceAudioEngine();
        const resetSpy = vi.spyOn(bridge, 'resetPlaybackSession');
        const sockets: MockSocket[] = [];
        const sessionIds = ['vs_reset_1', 'vs_reset_2', 'vs_reset_2'];
        let socketIdx = 0;

        const controller = new VoiceController({
          audioEngine: bridge,
          wsOptions: {
            url: 'ws://localhost:8080/api/v1/voice/ws',
            wsFactory: (_url, protocols) => {
              const s = new MockSocket();
              s.protocols = [...protocols];
              sockets.push(s);
              const sid = sessionIds[socketIdx++] ?? 'vs_reset_2';
              queueMicrotask(() => s.completeHandshake(1, sid));
              return s as unknown as WebSocket;
            },
          },
        });
        controllers.push(controller);
        await controller.connect();

        const sendJson = (sock: MockSocket, obj: Record<string, unknown>) =>
          sock.receive(JSON.stringify({ v: 1, epoch: 1, ...obj }));
        const sendPcm = (sock: MockSocket, generation: number, seq: number) =>
          sock.receive(
            encodeAudioFrame({
              version: 1,
              kind: FrameKind.Playback,
              flags: 0,
              streamId: 1,
              epoch: 1,
              generation,
              sequence: seq,
              payload: new Uint8Array(960).fill(7),
            })
          );

        // Session 1: pb_e1 / gen=1 frames enqueued on old node, then interrupted (flushes floor to 2).
        sendJson(sockets[0], {
          type: 'playback.start',
          playback_id: 'pb_e1',
          stream_id: 1,
          generation: 1,
          message_ids: ['m_e1'],
          kind: 'reply',
          audio: defaultAudioFormat(),
          total_frames: 2,
          start_seq: 0,
        });
        sendPcm(sockets[0], 1, 0);
        sendPcm(sockets[0], 1, 1);
        await vi.waitFor(() => expect(nodes).toHaveLength(1));
        const oldNode = nodes[0];
        const capturedOldHandler = oldNode.port.onmessage;
        sendJson(sockets[0], {
          type: 'playback.end',
          playback_id: 'pb_e1',
          generation: 1,
          reason: 'cancelled',
          last_sent_seq: 1,
        });

        // Reconnect with a CHANGED session_id resets the worklet session without closing AudioContext.
        sockets[0].drop(1006, 'network_drop');
        await controller.connect();
        expect(resetSpy).toHaveBeenCalledTimes(1);
        expect(contexts).toHaveLength(1);
        expect(contexts[0].state).toBe('running');

        // Session 2 reuses exact session-local pb_e1 / gen=1.
        sendJson(sockets[1], {
          type: 'playback.start',
          playback_id: 'pb_e1',
          stream_id: 1,
          generation: 1,
          message_ids: ['m_e1_new'],
          kind: 'reply',
          audio: defaultAudioFormat(),
          total_frames: 2,
          start_seq: 0,
        });
        sendPcm(sockets[1], 1, 0);
        sendPcm(sockets[1], 1, 1);
        await vi.waitFor(() => expect(nodes).toHaveLength(2));
        sendJson(sockets[1], {
          type: 'playback.end',
          playback_id: 'pb_e1',
          generation: 1,
          reason: 'generated',
          last_sent_seq: 1,
        });

        // Delayed old rendered report for gen=1 seq=1 yields NO playback.ack.
        const delayedOldReport = {
          data: {
            type: 'rendered',
            generation: 1,
            seq: 1,
            queueDepth: 0,
            consumed: true,
            nonzero: true,
            isCue: false,
          },
        } as MessageEvent;
        oldNode.port.onmessage?.(delayedOldReport);
        capturedOldHandler?.(delayedOldReport);

        const acksOnSock1 = () =>
          sockets[1].sent
            .filter((m): m is string => typeof m === 'string')
            .map((m) => JSON.parse(m) as Record<string, unknown>)
            .filter((m) => m.type === 'playback.ack');
        expect(acksOnSock1()).toHaveLength(0);

        // Fresh gen=1 frames on the new node drain and emit playback.ack(completed) once.
        const newNode = nodes[1];
        newNode.port.onmessage?.({
          data: {
            type: 'rendered',
            generation: 1,
            seq: 0,
            queueDepth: 1,
            consumed: true,
            nonzero: true,
            isCue: false,
          },
        } as MessageEvent);
        newNode.port.onmessage?.({
          data: {
            type: 'rendered',
            generation: 1,
            seq: 1,
            queueDepth: 0,
            consumed: true,
            nonzero: false,
            isCue: false,
          },
        } as MessageEvent);

        const completedAcks = acksOnSock1().filter((a) => a.status === 'completed');
        expect(completedAcks).toHaveLength(1);
        expect(completedAcks[0]).toMatchObject({
          playback_id: 'pb_e1',
          generation: 1,
          seq: 1,
          status: 'completed',
        });

        // Same-session reconnect (vs_reset_2 -> vs_reset_2) does NOT resetPlaybackSession.
        sockets[1].drop(1006, 'transient_drop');
        await controller.connect();
        expect(resetSpy).toHaveBeenCalledTimes(1);
        expect(nodes).toHaveLength(2);

        controller.destroyForTests();
      } finally {
        vi.unstubAllGlobals();
      }
    });

    it('fences delayed enqueue rejection and stale resolved continuation across changed session while preserving genuine failures', async () => {
      const nodes: Array<{
        port: {
          onmessage: ((e: MessageEvent) => void) | null;
          postMessage: ReturnType<typeof vi.fn>;
        };
        connect: ReturnType<typeof vi.fn>;
        disconnect: ReturnType<typeof vi.fn>;
      }> = [];
      const contexts: FakeAudioContext[] = [];

      class FakePlaybackNode {
        port = {
          onmessage: null as ((e: MessageEvent) => void) | null,
          postMessage: vi.fn(),
        };
        connect = vi.fn();
        disconnect = vi.fn();
        constructor() {
          nodes.push(this);
        }
      }

      class FakeAudioContext {
        state = 'running';
        destination = {};
        audioWorklet = { addModule: vi.fn().mockResolvedValue(undefined) };
        resume = vi.fn().mockResolvedValue(undefined);
        close = vi.fn().mockImplementation(() => {
          this.state = 'closed';
          return Promise.resolve();
        });
        constructor() {
          contexts.push(this);
        }
      }

      vi.stubGlobal('AudioContext', FakeAudioContext);
      vi.stubGlobal('AudioWorkletNode', FakePlaybackNode);
      try {
        const bridge = new BrowserVoiceAudioEngine();
        const flushSpy = vi.spyOn(bridge, 'flushPlayback');
        const sockets: MockSocket[] = [];
        const sessionIds = ['vs_rej_1', 'vs_rej_2'];
        let socketIdx = 0;

        const controller = new VoiceController({
          audioEngine: bridge,
          wsOptions: {
            url: 'ws://localhost:8080/api/v1/voice/ws',
            wsFactory: (_url, protocols) => {
              const s = new MockSocket();
              s.protocols = [...protocols];
              sockets.push(s);
              const sid = sessionIds[socketIdx++] ?? 'vs_rej_2';
              queueMicrotask(() => s.completeHandshake(1, sid));
              return s as unknown as WebSocket;
            },
          },
        });
        controllers.push(controller);
        await controller.connect();

        const sendJson = (sock: MockSocket, obj: Record<string, unknown>) =>
          sock.receive(JSON.stringify({ v: 1, epoch: 1, ...obj }));
        const sendPcm = (sock: MockSocket, generation: number, seq: number) =>
          sock.receive(
            encodeAudioFrame({
              version: 1,
              kind: FrameKind.Playback,
              flags: 0,
              streamId: 1,
              epoch: 1,
              generation,
              sequence: seq,
              payload: new Uint8Array(960).fill(7),
            })
          );

        // Session 1: pb_e1 / gen=1 seq=0 creates AudioContext; seq=1 suspends on resume().
        sendJson(sockets[0], {
          type: 'playback.start',
          playback_id: 'pb_e1',
          stream_id: 1,
          generation: 1,
          message_ids: ['m_e1'],
          kind: 'reply',
          audio: defaultAudioFormat(),
          total_frames: 2,
          start_seq: 0,
        });
        sendPcm(sockets[0], 1, 0);
        await vi.waitFor(() => expect(nodes).toHaveLength(1));

        const ctx = contexts[0];
        let rejectOldResume!: (err: Error) => void;
        ctx.state = 'suspended';
        ctx.resume.mockReturnValueOnce(
          new Promise<void>((_, reject) => {
            rejectOldResume = reject;
          })
        );
        sendPcm(sockets[0], 1, 1);
        expect(ctx.resume).toHaveBeenCalledTimes(1);
        ctx.state = 'running';

        // Reconnect with a CHANGED session_id and reuse pb_e1 / gen=1.
        sockets[0].drop(1006, 'network_drop');
        await controller.connect();

        sendJson(sockets[1], {
          type: 'playback.start',
          playback_id: 'pb_e1',
          stream_id: 1,
          generation: 1,
          message_ids: ['m_e1_new'],
          kind: 'reply',
          audio: defaultAudioFormat(),
          total_frames: 2,
          start_seq: 0,
        });
        sendPcm(sockets[1], 1, 0);
        sendPcm(sockets[1], 1, 1);
        await vi.waitFor(() => expect(nodes).toHaveLength(2));
        sendJson(sockets[1], {
          type: 'playback.end',
          playback_id: 'pb_e1',
          generation: 1,
          reason: 'generated',
          last_sent_seq: 1,
        });

        // Reject the OLD session's suspended resume() promise.
        flushSpy.mockClear();
        rejectOldResume(new Error('old resume rejected'));
        await new Promise((resolve) => setTimeout(resolve, 0));

        const sentJsonOnSock1 = () =>
          sockets[1].sent
            .filter((m): m is string => typeof m === 'string')
            .map((m) => JSON.parse(m) as Record<string, unknown>);

        // Zero stale ACK, zero session.cancel, zero flush from old rejection.
        expect(sentJsonOnSock1().filter((m) => m.type === 'playback.ack')).toHaveLength(0);
        expect(sentJsonOnSock1().filter((m) => m.type === 'session.cancel')).toHaveLength(0);
        expect(flushSpy).not.toHaveBeenCalled();

        // Fresh gen=1 frames on the new node drain and complete once.
        const newNode = nodes[1];
        newNode.port.onmessage?.({
          data: {
            type: 'rendered',
            generation: 1,
            seq: 0,
            queueDepth: 1,
            consumed: true,
            nonzero: true,
            isCue: false,
          },
        } as MessageEvent);
        newNode.port.onmessage?.({
          data: {
            type: 'rendered',
            generation: 1,
            seq: 1,
            queueDepth: 0,
            consumed: true,
            nonzero: true,
            isCue: false,
          },
        } as MessageEvent);

        const completedAcks = sentJsonOnSock1().filter(
          (m) => m.type === 'playback.ack' && m.status === 'completed'
        );
        expect(completedAcks).toHaveLength(1);
        expect(completedAcks[0]).toMatchObject({
          playback_id: 'pb_e1',
          generation: 1,
          seq: 1,
          status: 'completed',
        });

        // Genuine current-attempt enqueue failure still interrupts, cancels, and flushes.
        sendJson(sockets[1], {
          type: 'playback.start',
          playback_id: 'pb_e2',
          stream_id: 2,
          generation: 2,
          message_ids: ['m_e2'],
          kind: 'reply',
          audio: defaultAudioFormat(),
          total_frames: 1,
          start_seq: 0,
        });
        ctx.state = 'suspended';
        ctx.resume.mockRejectedValueOnce(new Error('autoplay blocked'));
        sendPcm(sockets[1], 2, 0);
        await vi.waitFor(() =>
          expect(
            sentJsonOnSock1().some(
              (m) =>
                m.type === 'playback.ack' && m.playback_id === 'pb_e2' && m.status === 'interrupted'
            )
          ).toBe(true)
        );
        expect(
          sentJsonOnSock1().some(
            (m) =>
              m.type === 'session.cancel' &&
              m.playback_id === 'pb_e2' &&
              m.reason === 'playback_error'
          )
        ).toBe(true);
        expect(flushSpy).toHaveBeenCalledWith(3);

        controller.destroyForTests();
      } finally {
        vi.unstubAllGlobals();
      }
    });
  });

  describe('playback PCM frame counters', () => {
    function makeNonzeroPcm(bytes = 960): Uint8Array {
      const buf = new Uint8Array(bytes);
      const view = new DataView(buf.buffer);
      for (let i = 0; i + 1 < bytes; i += 2) {
        view.setInt16(i, 1200, true);
      }
      return buf;
    }

    function sendPlaybackFrame(
      sock: MockSocket,
      generation: number,
      sequence: number,
      payload: Uint8Array,
      flags = 0
    ): void {
      sock.receive(
        encodeAudioFrame({
          version: 1,
          kind: FrameKind.Playback,
          flags,
          streamId: 1,
          epoch: 1,
          generation,
          sequence,
          payload,
        })
      );
    }

    it('wires explicit non-cue beginPlaybackAttempt/endPlaybackAttempt, tags unmarked cues, and tracks nonzero/silent/empty frames', async () => {
      const { controller, audio, sockets } = createHarness();
      const p = controller.connect();
      await vi.waitFor(() => expect(sockets).toHaveLength(1));
      sockets[0].completeHandshake(1, 'vs_counters_1');
      await p;

      const send = (obj: Record<string, unknown>) =>
        sockets[0].receive(JSON.stringify({ v: 1, epoch: 1, ...obj }));

      // 1. Accepted non-cue reply start binds attempt 1.
      send({
        type: 'playback.start',
        playback_id: 'pb_c1',
        stream_id: 1,
        generation: 1,
        message_ids: ['m_c1'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        total_frames: 4,
        start_seq: 0,
      });
      expect(audio.beganAttempts).toEqual([{ generation: 1, isCue: false }]);

      // Stream 4 frames: nonzero, silent, empty (0 bytes), nonzero.
      sendPlaybackFrame(sockets[0], 1, 0, makeNonzeroPcm());
      sendPlaybackFrame(sockets[0], 1, 1, new Uint8Array(960));
      sendPlaybackFrame(sockets[0], 1, 2, new Uint8Array(0));
      sendPlaybackFrame(sockets[0], 1, 3, makeNonzeroPcm());
      expect(audio.enqueuedFrameOptions.map((o) => o?.isCue)).toEqual([
        undefined,
        undefined,
        undefined,
        undefined,
      ]);

      send({
        type: 'playback.end',
        playback_id: 'pb_c1',
        generation: 1,
        reason: 'generated',
        last_sent_seq: 3,
      });

      audio.renderedCallback?.(1, 0, 3, { consumed: true, nonzero: true, isCue: false });
      audio.renderedCallback?.(1, 1, 2, { consumed: true, nonzero: false, isCue: false });
      audio.renderedCallback?.(1, 2, 1, { consumed: false, nonzero: false, isCue: false });
      audio.renderedCallback?.(1, 3, 0, { consumed: true, nonzero: true, isCue: false });

      expect(audio.endedAttempts).toEqual([1]);
      expect(controller.playbackFrameCountersSnapshot()).toEqual({
        renderedPcmFrames: 3,
        renderedNonzeroPcmFrames: 2,
      });
      expect(Object.keys(controller.playbackFrameCountersSnapshot()).sort()).toEqual([
        'renderedNonzeroPcmFrames',
        'renderedPcmFrames',
      ]);
      expect(controller.playbackMetricsSnapshot()).toMatchObject({
        renderedPcmFrames: 3,
        renderedNonzeroPcmFrames: 2,
      });

      // Verify playback.ack wire schema is unchanged (no counter fields added).
      const completedAcks = sockets[0].sent
        .filter((m): m is string => typeof m === 'string')
        .map((m) => JSON.parse(m) as Record<string, unknown>)
        .filter((m) => m.type === 'playback.ack' && m.status === 'completed');
      expect(completedAcks).toHaveLength(1);
      expect(completedAcks[0].seq).toBe(3);
      expect(completedAcks[0]).not.toHaveProperty('renderedPcmFrames');
      expect(completedAcks[0]).not.toHaveProperty('renderedNonzeroPcmFrames');

      // 2. Cue start (gen=2) neither calls beginPlaybackAttempt nor resets/pollutes speech counters,
      //    even when cue frames omit FrameFlags.Cue on the wire.
      send({
        type: 'playback.start',
        playback_id: 'pb_cue_2',
        stream_id: 2,
        generation: 2,
        kind: 'cue',
        audio: defaultAudioFormat(),
        total_frames: 2,
        start_seq: 0,
      });
      expect(audio.beganAttempts).toHaveLength(1);

      sendPlaybackFrame(sockets[0], 2, 0, makeNonzeroPcm(), FrameFlags.Cue);
      sendPlaybackFrame(sockets[0], 2, 1, makeNonzeroPcm(), 0); // unmarked cue frame
      expect(audio.enqueuedFrameOptions.slice(-2).map((o) => o?.isCue)).toEqual([true, true]);

      send({
        type: 'playback.end',
        playback_id: 'pb_cue_2',
        generation: 2,
        reason: 'generated',
        last_sent_seq: 1,
      });
      audio.renderedCallback?.(2, 0, 1, { consumed: true, nonzero: true, isCue: true });
      audio.renderedCallback?.(2, 1, 0, { consumed: true, nonzero: true, isCue: true });

      // Cue completion did not call endPlaybackAttempt and preserved reply 1's counts.
      expect(audio.endedAttempts).toEqual([1]);
      expect(controller.playbackFrameCountersSnapshot()).toEqual({
        renderedPcmFrames: 3,
        renderedNonzeroPcmFrames: 2,
      });
    });

    it('fences stale/interrupted attempts, resets on changed session ID, and blocks reused playback_id callbacks', async () => {
      const { controller, audio: engine, sockets } = createHarness();

      const p = controller.connect();
      await vi.waitFor(() => expect(sockets).toHaveLength(1));
      sockets[0].completeHandshake(1, 'vs_counters_engine');
      await p;

      const send = (obj: Record<string, unknown>) =>
        sockets[0].receive(JSON.stringify({ v: 1, epoch: 1, ...obj }));

      // Attempt 1 (gen=1): 2 nonzero frames, then interrupted by gen=2.
      send({
        type: 'playback.start',
        playback_id: 'pb_e1',
        stream_id: 1,
        generation: 1,
        message_ids: ['m_e1'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        total_frames: 4,
        start_seq: 0,
      });
      sendPlaybackFrame(sockets[0], 1, 0, makeNonzeroPcm());
      sendPlaybackFrame(sockets[0], 1, 1, makeNonzeroPcm());
      engine.renderedCallback?.(1, 0, 1, { consumed: true, nonzero: true, isCue: false });
      engine.renderedCallback?.(1, 1, 0, { consumed: true, nonzero: true, isCue: false });
      expect(controller.playbackFrameCountersSnapshot()).toEqual({
        renderedPcmFrames: 2,
        renderedNonzeroPcmFrames: 2,
      });
      const oldFirstAttemptRendered = engine.renderedCallback;

      // Stale generation start (gen=0) is rejected and must not reset counters.
      send({
        type: 'playback.start',
        playback_id: 'pb_stale',
        stream_id: 1,
        generation: 0,
        message_ids: ['m_stale'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        total_frames: 1,
        start_seq: 0,
      });
      expect(controller.playbackFrameCountersSnapshot()).toEqual({
        renderedPcmFrames: 2,
        renderedNonzeroPcmFrames: 2,
      });

      // Interrupted attempt keeps partial totals until next accepted non-cue start.
      send({
        type: 'playback.end',
        playback_id: 'pb_e1',
        generation: 1,
        reason: 'cancelled',
        last_sent_seq: 1,
      });
      // Late rendered callback for flushed gen=1 is ignored.
      engine.renderedCallback?.(1, 2, 0, { consumed: true, nonzero: true, isCue: false });
      expect(controller.playbackFrameCountersSnapshot()).toEqual({
        renderedPcmFrames: 2,
        renderedNonzeroPcmFrames: 2,
      });

      // Attempt 2 (gen=2): resets counters cleanly, ignores cue-flagged frame inside stream.
      send({
        type: 'playback.start',
        playback_id: 'pb_e2',
        stream_id: 2,
        generation: 2,
        message_ids: ['m_e2'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        total_frames: 3,
        start_seq: 0,
      });
      expect(controller.playbackFrameCountersSnapshot()).toEqual({
        renderedPcmFrames: 0,
        renderedNonzeroPcmFrames: 0,
      });
      sendPlaybackFrame(sockets[0], 2, 0, new Uint8Array(960));
      sendPlaybackFrame(sockets[0], 2, 1, makeNonzeroPcm(), FrameFlags.Cue);
      sendPlaybackFrame(sockets[0], 2, 2, makeNonzeroPcm());
      expect(engine.enqueuedFrameOptions.slice(-3).map((o) => o?.isCue)).toEqual([
        undefined,
        true,
        undefined,
      ]);

      send({
        type: 'playback.end',
        playback_id: 'pb_e2',
        generation: 2,
        reason: 'generated',
        last_sent_seq: 2,
      });
      engine.renderedCallback?.(2, 0, 2, { consumed: true, nonzero: false, isCue: false });
      engine.renderedCallback?.(2, 1, 1, { consumed: true, nonzero: true, isCue: true });
      engine.renderedCallback?.(2, 2, 0, { consumed: true, nonzero: true, isCue: false });
      // Stale gen=1 callback after gen=2 is ignored.
      engine.renderedCallback?.(1, 3, 0, { consumed: true, nonzero: true, isCue: false });

      expect(controller.playbackFrameCountersSnapshot()).toEqual({
        renderedPcmFrames: 2,
        renderedNonzeroPcmFrames: 1,
      });
      expect(controller.playbackMetricsSnapshot()).toMatchObject({
        renderedPcmFrames: 2,
        renderedNonzeroPcmFrames: 1,
      });

      // Capture the old session's rendered callback before disconnecting.
      const staleOldSessionRendered = engine.renderedCallback;

      // 1. Reconnect with a NEW session ID clears counters to 0/0 and resets the
      //    generation fence so fresh low-generation playback (gen=1) counts cleanly.
      sockets[0].drop(1006, 'network_drop');
      const p2 = controller.connect();
      expect(sockets).toHaveLength(2);
      sockets[1].completeHandshake(1, 'vs_new_session');
      await p2;

      expect(controller.playbackFrameCountersSnapshot()).toEqual({
        renderedPcmFrames: 0,
        renderedNonzeroPcmFrames: 0,
      });

      // 2. Late callback from the old session is excluded before and during new playback.
      staleOldSessionRendered?.(2, 9, 0, { consumed: true, nonzero: true, isCue: false });
      expect(controller.playbackFrameCountersSnapshot()).toEqual({
        renderedPcmFrames: 0,
        renderedNonzeroPcmFrames: 0,
      });

      const sendNew = (obj: Record<string, unknown>) =>
        sockets[1].receive(JSON.stringify({ v: 1, epoch: 1, ...obj }));
      // Reuse the exact session-local playback_id ('pb_e1') and gen=1 from the prior session.
      sendNew({
        type: 'playback.start',
        playback_id: 'pb_e1',
        stream_id: 1,
        generation: 1,
        message_ids: ['m_new_1'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        total_frames: 2,
        start_seq: 0,
      });
      sendPlaybackFrame(sockets[1], 1, 0, makeNonzeroPcm());
      sendPlaybackFrame(sockets[1], 1, 1, new Uint8Array(960));
      // Late old-session callbacks (both reused pb_e1/gen=1 and higher gen=2) must be fenced out.
      oldFirstAttemptRendered?.(1, 0, 0, { consumed: true, nonzero: true, isCue: false });
      expect(controller.playbackFrameCountersSnapshot()).toEqual({
        renderedPcmFrames: 0,
        renderedNonzeroPcmFrames: 0,
      });
      staleOldSessionRendered?.(2, 10, 0, { consumed: true, nonzero: true, isCue: false });
      expect(controller.playbackFrameCountersSnapshot()).toEqual({
        renderedPcmFrames: 0,
        renderedNonzeroPcmFrames: 0,
      });

      sendNew({
        type: 'playback.end',
        playback_id: 'pb_e1',
        generation: 1,
        reason: 'generated',
        last_sent_seq: 1,
      });
      engine.renderedCallback?.(1, 0, 1, { consumed: true, nonzero: true, isCue: false });
      engine.renderedCallback?.(1, 1, 0, { consumed: true, nonzero: false, isCue: false });

      expect(controller.playbackFrameCountersSnapshot()).toEqual({
        renderedPcmFrames: 2,
        renderedNonzeroPcmFrames: 1,
      });
      const newSessionAcks = sockets[1].sent
        .filter((m): m is string => typeof m === 'string')
        .map((m) => JSON.parse(m) as Record<string, unknown>)
        .filter((m) => m.type === 'playback.ack');
      const newSessionCompletedAcks = newSessionAcks.filter((a) => a.status === 'completed');
      expect(newSessionCompletedAcks).toHaveLength(1);
      expect(newSessionCompletedAcks[0]).toMatchObject({
        playback_id: 'pb_e1',
        generation: 1,
        seq: 1,
        status: 'completed',
      });
      expect(newSessionAcks.every((a) => a.playback_id === 'pb_e1')).toBe(true);

      controller.teardown('account_teardown');
      expect(controller.playbackFrameCountersSnapshot()).toEqual({
        renderedPcmFrames: 0,
        renderedNonzeroPcmFrames: 0,
      });
      controller.destroyForTests();
    });

    it('retains interrupted counts across same-session reconnect until next accepted non-cue resume', async () => {
      const { controller, audio, sockets } = createHarness();
      await controller.connect();
      expect(sockets).toHaveLength(1);

      const send1 = (obj: Record<string, unknown>) =>
        sockets[0].receive(JSON.stringify({ v: 1, epoch: 1, ...obj }));

      send1({
        type: 'playback.start',
        playback_id: 'pb_same_1',
        stream_id: 1,
        generation: 1,
        message_ids: ['m_same_1'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        total_frames: 4,
        start_seq: 0,
      });
      sendPlaybackFrame(sockets[0], 1, 0, makeNonzeroPcm());
      sendPlaybackFrame(sockets[0], 1, 1, new Uint8Array(960));
      audio.renderedCallback?.(1, 0, 1, { consumed: true, nonzero: true, isCue: false });
      audio.renderedCallback?.(1, 1, 0, { consumed: true, nonzero: false, isCue: false });
      const interruptedRendered = audio.renderedCallback;

      expect(controller.playbackFrameCountersSnapshot()).toEqual({
        renderedPcmFrames: 2,
        renderedNonzeroPcmFrames: 1,
      });

      // Drop and reconnect to the SAME session_id ('vs_sim_1'): interrupted counts must be retained.
      sockets[0].drop(1006, 'network_drop');
      await controller.connect();
      expect(sockets).toHaveLength(2);

      expect(controller.playbackFrameCountersSnapshot()).toEqual({
        renderedPcmFrames: 2,
        renderedNonzeroPcmFrames: 1,
      });

      // Late callback from interrupted attempt is excluded.
      interruptedRendered?.(1, 2, 0, { consumed: true, nonzero: true, isCue: false });
      expect(controller.playbackFrameCountersSnapshot()).toEqual({
        renderedPcmFrames: 2,
        renderedNonzeroPcmFrames: 1,
      });

      // Accepted non-cue resume resets counts and tracks the new attempt.
      const send2 = (obj: Record<string, unknown>) =>
        sockets[1].receive(JSON.stringify({ v: 1, epoch: 1, ...obj }));
      send2({
        type: 'playback.start',
        playback_id: 'pb_same_2',
        stream_id: 2,
        generation: 2,
        message_ids: ['m_same_1'],
        kind: 'reply',
        audio: defaultAudioFormat(),
        total_frames: 1,
        start_seq: 0,
      });
      expect(controller.playbackFrameCountersSnapshot()).toEqual({
        renderedPcmFrames: 0,
        renderedNonzeroPcmFrames: 0,
      });
      sendPlaybackFrame(sockets[1], 2, 0, makeNonzeroPcm());
      send2({
        type: 'playback.end',
        playback_id: 'pb_same_2',
        generation: 2,
        reason: 'generated',
        last_sent_seq: 0,
      });
      audio.renderedCallback?.(2, 0, 0, { consumed: true, nonzero: true, isCue: false });

      expect(controller.playbackFrameCountersSnapshot()).toEqual({
        renderedPcmFrames: 1,
        renderedNonzeroPcmFrames: 1,
      });
      controller.destroyForTests();
    });
  });

  describe('manual Play binding and proactive playback tracking', () => {
    it('exposes fail-closed getManualPlayBinding() without regenerating device_id and isolates activeProactivePlaybackUpdateIds', async () => {
      const { controller, sockets } = createHarness({ autoHandshake: false });

      // Disconnected: fail-closed binding snapshot.
      const disconnected = controller.getManualPlayBinding();
      expect(disconnected.connected).toBe(false);
      expect(disconnected.sessionId).toBeNull();
      expect(disconnected.leaseGeneration).toBe(0);
      expect(disconnected.installationId).toMatch(/^vi_/);
      expect(disconnected.deviceId).toMatch(/^vd_/);

      // Connected owner with continuity lease.
      void controller.connect();
      await vi.waitFor(() => expect(sockets.length).toBe(1));
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'session.ready',
          session_id: 'vs_mp_1',
          epoch: 3,
          audio: defaultAudioFormat(),
          credit_window_frames: 12,
          idle_timeout_ms: 60000,
          pending_count: 0,
          reconciled: true,
          capabilities: ['spoken_confirm_v1', 'continuity', 'proactive'],
          continuation_id: 'vc_mp_1',
          playback_owner: true,
          playback_lease_generation: 4,
        })
      );

      const connected = controller.getManualPlayBinding();
      expect(connected).toEqual({
        connected: true,
        playbackOwner: true,
        installationId: disconnected.installationId,
        deviceId: disconnected.deviceId,
        sessionId: 'vs_mp_1',
        sessionEpoch: 3,
        leaseGeneration: 4,
      });

      // Proactive playback populates activeProactivePlaybackUpdateIds only, never activeReplyPlaybackMessageIds.
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'playback.start',
          epoch: 3,
          playback_id: 'pb_proactive_1',
          stream_id: 1,
          generation: 1,
          message_ids: ['upd-proactive-1'],
          kind: 'proactive_update',
          audio: defaultAudioFormat(),
          total_frames: 1,
          start_seq: 0,
        })
      );
      expect(controller.getState().activeProactivePlaybackUpdateIds).toEqual(['upd-proactive-1']);
      expect(controller.getState().activeReplyPlaybackMessageIds).toEqual([]);

      // Lease loss reflects immediately in getManualPlayBinding().
      sockets[0].receive(
        JSON.stringify({
          v: 1,
          type: 'playback.lease',
          epoch: 3,
          owner: false,
          generation: 5,
        })
      );
      expect(controller.getManualPlayBinding().playbackOwner).toBe(false);
      expect(controller.getManualPlayBinding().leaseGeneration).toBe(5);

      controller.disconnect();
      expect(controller.getState().activeProactivePlaybackUpdateIds).toEqual([]);
      expect(controller.getManualPlayBinding().connected).toBe(false);
      controller.destroyForTests();
    });

    it('proactive.card wakes mounted wake listeners without exposing raw WS payloads and falls back to badge hydration when unmounted', async () => {
      resetVoiceProactiveStoreForTests();
      const store = getVoiceProactiveStore();
      const { controller, sockets } = createHarness({ autoHandshake: false });
      const fetchMock = vi.fn<(input: string, init?: RequestInit) => Promise<Response>>();
      vi.stubGlobal('fetch', fetchMock);

      try {
        void controller.connect();
        await vi.waitFor(() => expect(sockets.length).toBe(1));
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            session_id: 'vs_pc_1',
            epoch: 1,
            audio: defaultAudioFormat(),
            credit_window_frames: 12,
            idle_timeout_ms: 60000,
            pending_count: 0,
            reconciled: true,
            capabilities: ['spoken_confirm_v1', 'continuity', 'proactive'],
            continuation_id: 'vc_pc_1',
            playback_owner: true,
            playback_lease_generation: 1,
          })
        );

        // 1. Mounted panel listener present: routes through wake path with no raw WS payload fields.
        const wakes: VoiceProactiveWakeDetail[] = [];
        const unsubscribe = store.subscribeWake((detail) => {
          wakes.push(detail);
        });

        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'proactive.card',
            epoch: 1,
            update_id: 'upd-beta',
            cursor_seq: 12,
            revision: 1,
            sender: 'RawUntrustedSender',
            project: 'RawProject',
            category: 'blocker',
            topic_state: 'open',
            delivery_status: 'pending',
            summary: 'RAW UNTRUSTED WS SUMMARY MUST NOT BE EXPOSED',
            created_at: '2026-12-28T20:01:00Z',
          })
        );

        expect(wakes).toHaveLength(1);
        expect(wakes[0]).toEqual({ kind: 'update_changed', update_id: 'upd-beta' });
        expect(Object.keys(wakes[0]!)).not.toContain('summary');
        expect(Object.keys(wakes[0]!)).not.toContain('sender');
        expect(Object.keys(wakes[0]!)).not.toContain('project');
        // Mounted panel handles authorized fetch; store must not independently call hydrateUnreadCount().
        expect(fetchMock).not.toHaveBeenCalled();

        // 2. No panel mounted: falls back to hydrateUnreadCount() to update badge count.
        unsubscribe();
        fetchMock
          .mockResolvedValueOnce(
            new Response(
              JSON.stringify({
                updates: [
                  {
                    id: 'upd-gamma',
                    owner_user_id: 'user-1',
                    source_key: 'message:msg-g',
                    source_message_id: 'msg-g',
                    source_conversation_id: 'conv-g',
                    project_id: 'proj-1',
                    sender_agent_id: 'agent-g',
                    sender_agent_slug: 'Gamma',
                    project_slug: 'Atlas',
                    category: 'blocker',
                    topic_revision: 1,
                    topic_state: 'open',
                    summary: 'Authorized summary',
                    delivery_status: 'pending',
                    seen_at: null,
                    snooze_next_session: false,
                    claimed_lease_gen: 0,
                    attempt_state: 'none',
                    cursor_seq: 13,
                    revision: 1,
                    created_at: '2026-12-28T20:02:00Z',
                    updated_at: '2026-12-28T20:02:00Z',
                    expires_at: '2027-01-04T20:02:00Z',
                  },
                ],
                next_cursor: 13,
                server_time: '2026-12-28T20:02:01Z',
                unread_pending_count: 1,
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          )
          .mockResolvedValueOnce(
            new Response(
              JSON.stringify({
                updates: [],
                next_cursor: 13,
                server_time: '2026-12-28T20:02:01Z',
                unread_pending_count: 0,
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );

        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'proactive.card',
            epoch: 1,
            update_id: 'upd-gamma',
            cursor_seq: 13,
            revision: 1,
            sender: 'RawGamma',
            project: 'RawProject',
            category: 'blocker',
            topic_state: 'open',
            delivery_status: 'pending',
            summary: 'Raw summary',
            created_at: '2026-12-28T20:02:00Z',
          })
        );

        await vi.waitFor(() => {
          expect(store.getState().unreadPendingCount).toBe(1);
        });
        expect(fetchMock).toHaveBeenCalled();
      } finally {
        controller.disconnect();
        controller.destroyForTests();
        resetVoiceProactiveStoreForTests();
        vi.unstubAllGlobals();
      }
    });

    it('routes proactive_update captions and replays strictly by updateId without leaking into Requests', async () => {
      resetVoiceProactiveStoreForTests();
      const { controller, sockets, audio } = createHarness();
      try {
        void controller.connect();
        await vi.waitFor(() => expect(sockets.length).toBe(1));
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            session_id: 'vs_cap_1',
            epoch: 1,
            audio: defaultAudioFormat(),
            credit_window_frames: 12,
            idle_timeout_ms: 60000,
            pending_count: 0,
            reconciled: true,
            capabilities: ['spoken_confirm_v1', 'continuity', 'proactive'],
            continuation_id: 'vc_cap_1',
            playback_owner: true,
            playback_lease_generation: 1,
          })
        );

        // Initial spoken proactive update: interim -> final -> completed.
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'playback.start',
            epoch: 1,
            playback_id: 'pb_upd_1',
            stream_id: 1,
            generation: 1,
            message_ids: ['upd-1'],
            kind: 'proactive_update',
            audio: defaultAudioFormat(),
            total_frames: 1,
            start_seq: 0,
          })
        );
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 1,
            speaker: 'assistant',
            span_id: 'cap_upd_1',
            seq: 1,
            text: 'Build agent finished',
            final: false,
            playback_id: 'pb_upd_1',
            generation: 1,
          })
        );
        expect(controller.getState().captions).toEqual([]);
        expect(controller.getState().feedItems).toEqual([]);
        expect(controller.getState().proactiveUpdateCaptions?.['upd-1']).toMatchObject({
          spanId: 'cap_upd_1',
          playbackId: 'pb_upd_1',
          text: 'Build agent finished',
          final: false,
        });

        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 1,
            speaker: 'assistant',
            span_id: 'cap_upd_1',
            seq: 2,
            text: 'Build agent finished on Atlas.',
            final: true,
            playback_id: 'pb_upd_1',
            generation: 1,
          })
        );
        sockets[0].receive(
          encodeAudioFrame({
            version: 1,
            kind: FrameKind.Playback,
            flags: 0,
            streamId: 1,
            epoch: 1,
            generation: 1,
            sequence: 0,
            payload: new Uint8Array(960).fill(1),
          })
        );
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'playback.end',
            epoch: 1,
            playback_id: 'pb_upd_1',
            generation: 1,
            reason: 'generated',
            last_sent_seq: 0,
          })
        );
        audio.renderedCallback?.(1, 0);
        expect(controller.getState().proactiveUpdateCaptions?.['upd-1']).toMatchObject({
          spanId: 'cap_upd_1',
          playbackId: 'pb_upd_1',
          text: 'Build agent finished on Atlas.',
          final: true,
          playbackCompleted: true,
        });
        expect(controller.getState().captions).toEqual([]);

        // Replay of the same updateId replaces in place rather than duplicating rows or leaking to Requests.
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'playback.start',
            epoch: 1,
            playback_id: 'pb_upd_2',
            stream_id: 2,
            generation: 2,
            message_ids: ['upd-1'],
            kind: 'proactive_update',
            audio: defaultAudioFormat(),
            total_frames: 1,
            start_seq: 0,
          })
        );
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 1,
            speaker: 'assistant',
            span_id: 'cap_upd_2',
            seq: 3,
            text: 'Build agent finished',
            final: false,
            playback_id: 'pb_upd_2',
            generation: 2,
          })
        );
        expect(Object.keys(controller.getState().proactiveUpdateCaptions ?? {})).toEqual(['upd-1']);
        expect(controller.getState().proactiveUpdateCaptions?.['upd-1']).toMatchObject({
          spanId: 'cap_upd_2',
          playbackId: 'pb_upd_2',
          text: 'Build agent finished',
          final: false,
        });

        // Stale late interrupted and late final captions for generation 1 (pb_upd_1) after
        // generation 2 replay must be suppressed rather than overwriting pb_upd_2 or leaking to Requests.
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 1,
            speaker: 'assistant',
            span_id: 'cap_upd_1',
            seq: 4,
            text: 'Earlier interrupted playback',
            final: true,
            interrupted: true,
            playback_id: 'pb_upd_1',
            generation: 1,
          })
        );
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 1,
            speaker: 'assistant',
            span_id: 'cap_upd_1',
            seq: 5,
            text: 'Earlier late final playback',
            final: true,
            playback_id: 'pb_upd_1',
            generation: 1,
          })
        );
        expect(controller.getState().proactiveUpdateCaptions?.['upd-1']).toMatchObject({
          spanId: 'cap_upd_2',
          playbackId: 'pb_upd_2',
          text: 'Build agent finished',
          final: false,
        });
        expect(controller.getState().captions).toEqual([]);
        expect(controller.getState().feedItems).toEqual([]);

        // Valid late final for the CURRENT playback (pb_upd_2) after completion is retained.
        sockets[0].receive(
          encodeAudioFrame({
            version: 1,
            kind: FrameKind.Playback,
            flags: 0,
            streamId: 2,
            epoch: 1,
            generation: 2,
            sequence: 0,
            payload: new Uint8Array(960).fill(2),
          })
        );
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'playback.end',
            epoch: 1,
            playback_id: 'pb_upd_2',
            generation: 2,
            reason: 'generated',
            last_sent_seq: 0,
          })
        );
        audio.renderedCallback?.(2, 0);
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 1,
            speaker: 'assistant',
            span_id: 'cap_upd_2',
            seq: 6,
            text: 'Build agent finished on Atlas.',
            final: true,
            playback_id: 'pb_upd_2',
            generation: 2,
          })
        );
        expect(controller.getState().proactiveUpdateCaptions?.['upd-1']).toMatchObject({
          spanId: 'cap_upd_2',
          playbackId: 'pb_upd_2',
          text: 'Build agent finished on Atlas.',
          final: true,
          playbackCompleted: true,
        });
        expect(controller.getState().captions).toEqual([]);
        expect(controller.getState().feedItems).toEqual([]);

        // Distinct updateId with identical text keeps its own entry (zero body-string deduplication).
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'playback.start',
            epoch: 1,
            playback_id: 'pb_upd_3',
            stream_id: 3,
            generation: 3,
            message_ids: ['upd-2'],
            kind: 'proactive_update',
            audio: defaultAudioFormat(),
            total_frames: 1,
            start_seq: 0,
          })
        );
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 1,
            speaker: 'assistant',
            span_id: 'cap_upd_3',
            seq: 4,
            text: 'Build agent finished on Atlas.',
            final: true,
            playback_id: 'pb_upd_3',
            generation: 3,
          })
        );
        expect(Object.keys(controller.getState().proactiveUpdateCaptions ?? {})).toEqual([
          'upd-1',
          'upd-2',
        ]);
        expect(controller.getState().proactiveUpdateCaptions?.['upd-2']?.spanId).toBe('cap_upd_3');
        expect(controller.getState().captions).toEqual([]);

        // Chat handoff clears proactive captions alongside Requests captions.
        controller.prepareChatHandoff();
        expect(controller.getState().proactiveUpdateCaptions).toEqual({});
        expect(controller.getState().proactiveDigestCaptions).toEqual({});
      } finally {
        controller.disconnect();
        controller.destroyForTests();
        resetVoiceProactiveStoreForTests();
      }
    });

    it('routes proactive_digest captions by digestId, suppresses muted proactive captions, and leaves voice-initiated triage untouched in Requests', async () => {
      resetVoiceProactiveStoreForTests();
      const { controller, sockets } = createHarness();
      try {
        void controller.connect();
        await vi.waitFor(() => expect(sockets.length).toBe(1));
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            session_id: 'vs_cap_2',
            epoch: 1,
            audio: defaultAudioFormat(),
            credit_window_frames: 12,
            idle_timeout_ms: 60000,
            pending_count: 0,
            reconciled: true,
            capabilities: ['spoken_confirm_v1', 'continuity', 'proactive'],
            continuation_id: 'vc_cap_2',
            playback_owner: true,
            playback_lease_generation: 1,
          })
        );

        // proactive_digest routes to proactiveDigestCaptions, fences stale replays, and retains valid current late finals.
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'playback.start',
            epoch: 1,
            playback_id: 'pb_dig_1',
            stream_id: 1,
            generation: 1,
            message_ids: ['dig-1'],
            kind: 'proactive_digest',
            audio: defaultAudioFormat(),
            total_frames: 1,
            start_seq: 0,
          })
        );
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 1,
            speaker: 'assistant',
            span_id: 'cap_dig_1',
            seq: 1,
            text: 'You have 2 updates from 1 project.',
            final: true,
            playback_id: 'pb_dig_1',
            generation: 1,
          })
        );
        expect(controller.getState().captions).toEqual([]);
        expect(controller.getState().proactiveDigestCaptions?.['dig-1']).toMatchObject({
          spanId: 'cap_dig_1',
          playbackId: 'pb_dig_1',
          text: 'You have 2 updates from 1 project.',
        });

        // Replay digest with pb_dig_2 (gen 2), then deliver late interrupted for pb_dig_1 (gen 1)
        // and valid late final for pb_dig_2 (gen 2).
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'playback.start',
            epoch: 1,
            playback_id: 'pb_dig_2',
            stream_id: 10,
            generation: 2,
            message_ids: ['dig-1'],
            kind: 'proactive_digest',
            audio: defaultAudioFormat(),
            total_frames: 1,
            start_seq: 0,
          })
        );
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 1,
            speaker: 'assistant',
            span_id: 'cap_dig_2',
            seq: 1,
            text: 'You have 2 updates',
            final: false,
            playback_id: 'pb_dig_2',
            generation: 2,
          })
        );
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 1,
            speaker: 'assistant',
            span_id: 'cap_dig_1',
            seq: 2,
            text: 'Stale interrupted digest caption',
            final: true,
            interrupted: true,
            playback_id: 'pb_dig_1',
            generation: 1,
          })
        );
        expect(controller.getState().proactiveDigestCaptions?.['dig-1']).toMatchObject({
          spanId: 'cap_dig_2',
          playbackId: 'pb_dig_2',
          text: 'You have 2 updates',
          final: false,
        });
        expect(controller.getState().captions).toEqual([]);

        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 1,
            speaker: 'assistant',
            span_id: 'cap_dig_2',
            seq: 2,
            text: 'You have 2 updates from 1 project.',
            final: true,
            playback_id: 'pb_dig_2',
            generation: 2,
          })
        );
        expect(controller.getState().proactiveDigestCaptions?.['dig-1']).toMatchObject({
          spanId: 'cap_dig_2',
          playbackId: 'pb_dig_2',
          text: 'You have 2 updates from 1 project.',
          final: true,
        });
        expect(controller.getState().captions).toEqual([]);

        // Redacted or revoked proactive.card clears cached spoken caption and suppresses in-flight captions for that card.
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'playback.start',
            epoch: 1,
            playback_id: 'pb_redact_1',
            stream_id: 11,
            generation: 3,
            message_ids: ['upd-redact'],
            kind: 'proactive_update',
            audio: defaultAudioFormat(),
            total_frames: 1,
            start_seq: 0,
          })
        );
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 1,
            speaker: 'assistant',
            span_id: 'cap_redact_1',
            seq: 1,
            text: 'Sensitive update details.',
            final: false,
            playback_id: 'pb_redact_1',
            generation: 3,
          })
        );
        expect(controller.getState().proactiveUpdateCaptions?.['upd-redact']?.text).toBe(
          'Sensitive update details.'
        );
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'proactive.card',
            epoch: 1,
            update_id: 'upd-redact',
            cursor_seq: 50,
            revision: 2,
            sender: 'Build',
            project: 'Atlas',
            category: 'blocker',
            topic_state: 'open',
            delivery_status: 'card_only',
            summary: '',
            created_at: '2026-12-28T20:02:00Z',
          })
        );
        expect(controller.getState().proactiveUpdateCaptions?.['upd-redact']).toBeUndefined();
        // Evict pb_redact_1 from the bounded playbackProactiveMeta map with >100 later proactive starts,
        // then verify a late final caption for the evicted redacted playback_id fails closed and never leaks to Requests.
        for (let i = 0; i < 101; i++) {
          sockets[0].receive(
            JSON.stringify({
              v: 1,
              type: 'playback.start',
              epoch: 1,
              playback_id: `pb_later_${i}`,
              stream_id: 12 + i,
              generation: 4 + i,
              message_ids: [`upd-later-${i}`],
              kind: 'proactive_update',
              audio: defaultAudioFormat(),
              total_frames: 1,
              start_seq: 0,
            })
          );
        }
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 1,
            speaker: 'assistant',
            span_id: 'cap_redact_1',
            seq: 2,
            text: 'Sensitive update details final.',
            final: true,
            playback_id: 'pb_redact_1',
            generation: 3,
          })
        );
        expect(controller.getState().proactiveUpdateCaptions?.['upd-redact']).toBeUndefined();
        expect(controller.getState().captions).toEqual([]);

        // Voice-initiated triage (proactive_update with empty message_ids and populated utterance_id) stays in Requests.
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'playback.start',
            epoch: 1,
            playback_id: 'pb_triage_1',
            stream_id: 2,
            generation: 2,
            kind: 'proactive_update',
            audio: defaultAudioFormat(),
            total_frames: 1,
            start_seq: 0,
          })
        );
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 1,
            speaker: 'assistant',
            span_id: 'cap_triage_1',
            seq: 2,
            text: 'You have one open blocker from Build.',
            final: true,
            playback_id: 'pb_triage_1',
            generation: 2,
            utterance_id: 'utt_triage_1',
          })
        );
        expect(controller.getState().captions.map((c) => c.spanId)).toEqual(['cap_triage_1']);
        expect(controller.getState().proactiveUpdateCaptions).toEqual({});

        // Muted device cancels proactive_update and drops any synchronous in-flight caption.
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            session_id: 'vs_cap_2',
            epoch: 2,
            audio: defaultAudioFormat(),
            credit_window_frames: 12,
            idle_timeout_ms: 60000,
            pending_count: 0,
            reconciled: true,
            capabilities: ['spoken_confirm_v1', 'continuity', 'proactive'],
            continuation_id: 'vc_cap_2',
            playback_owner: true,
            playback_lease_generation: 2,
            device_muted: true,
            device_announcements_allowed: true,
          })
        );
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'playback.start',
            epoch: 2,
            playback_id: 'pb_muted_1',
            stream_id: 113,
            generation: 105,
            message_ids: ['upd-muted'],
            kind: 'proactive_update',
            audio: defaultAudioFormat(),
            total_frames: 1,
            start_seq: 0,
          })
        );
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 2,
            speaker: 'assistant',
            span_id: 'cap_muted_1',
            seq: 3,
            text: 'Muted proactive caption should not appear.',
            final: true,
            playback_id: 'pb_muted_1',
            generation: 105,
          })
        );
        expect(controller.getState().captions.map((c) => c.spanId)).toEqual(['cap_triage_1']);
        expect(controller.getState().proactiveUpdateCaptions?.['upd-muted']).toBeUndefined();
      } finally {
        controller.disconnect();
        controller.destroyForTests();
        resetVoiceProactiveStoreForTests();
      }
    });

    it('fails closed via eviction watermark after playback ends, respects epoch boundaries, and passes valid reply/triage/user/above-watermark captions', async () => {
      resetVoiceProactiveStoreForTests();
      const { controller, sockets } = createHarness({ autoHandshake: false });
      try {
        void controller.connect();
        await vi.waitFor(() => expect(sockets.length).toBe(1));
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            session_id: 'vs_evict_1',
            epoch: 1,
            audio: defaultAudioFormat(),
            credit_window_frames: 12,
            idle_timeout_ms: 60000,
            pending_count: 0,
            reconciled: true,
            capabilities: ['spoken_confirm_v1', 'continuity', 'proactive'],
            continuation_id: 'vc_evict_1',
            playback_owner: true,
            playback_lease_generation: 1,
          })
        );

        // Redact a proactive update and evict it from playbackProactiveMeta with 101 later starts.
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'playback.start',
            epoch: 1,
            playback_id: 'pb_redact_evict',
            stream_id: 1,
            generation: 1,
            message_ids: ['upd-redact-evict'],
            kind: 'proactive_update',
            audio: defaultAudioFormat(),
            total_frames: 1,
            start_seq: 0,
          })
        );
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'proactive.card',
            epoch: 1,
            update_id: 'upd-redact-evict',
            cursor_seq: 10,
            revision: 2,
            sender: 'Build',
            project: 'Atlas',
            category: 'blocker',
            topic_state: 'open',
            delivery_status: 'card_only',
            summary: '',
            created_at: '2026-12-28T20:02:00Z',
          })
        );
        for (let i = 0; i < 101; i++) {
          sockets[0].receive(
            JSON.stringify({
              v: 1,
              type: 'playback.start',
              epoch: 1,
              playback_id: `pb_fill_${i}`,
              stream_id: 2 + i,
              generation: 2 + i,
              message_ids: [`upd-fill-${i}`],
              kind: 'proactive_update',
              audio: defaultAudioFormat(),
              total_frames: 1,
              start_seq: 0,
            })
          );
        }

        // Reconnect with a new session_id on the same epoch so resetPlaybackTracking() clears
        // activePlaybackGeneration (0) and activePlaybackId (null); only the eviction watermark remains.
        sockets[0].drop(1006, 'network_drop');
        void controller.connect();
        await vi.waitFor(() => expect(sockets.length).toBe(2));
        sockets[1].receive(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            session_id: 'vs_evict_2',
            epoch: 1,
            audio: defaultAudioFormat(),
            credit_window_frames: 12,
            idle_timeout_ms: 60000,
            pending_count: 0,
            reconciled: true,
            capabilities: ['spoken_confirm_v1', 'continuity', 'proactive'],
            continuation_id: 'vc_evict_2',
            playback_owner: true,
            playback_lease_generation: 2,
          })
        );
        expect(controller.getState().playbackActive).toBe(false);
        expect(controller.getState().activePlaybackId).toBeNull();

        // Late final for the evicted redacted playback_id must fail closed via watermark alone.
        sockets[1].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 1,
            speaker: 'assistant',
            span_id: 'cap_redact_evict_late',
            seq: 2,
            text: 'Redacted canary after playback ended.',
            final: true,
            playback_id: 'pb_redact_evict',
            generation: 1,
          })
        );
        expect(controller.getState().captions).toEqual([]);

        // Valid captions after eviction pass through unaffected:
        // 1. Same-epoch caption with generation above the eviction watermark.
        sockets[1].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 1,
            speaker: 'assistant',
            span_id: 'cap_above_wm',
            seq: 1,
            text: 'Same-epoch caption above watermark.',
            final: true,
            playback_id: 'pb_above_wm',
            generation: 200,
          })
        );
        // 2. Epoch boundary: advance socket to epoch 2; reset generation 1 is not suppressed by epoch-1 watermark.
        sockets[1].receive(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            session_id: 'vs_evict_2',
            epoch: 2,
            audio: defaultAudioFormat(),
            credit_window_frames: 12,
            idle_timeout_ms: 60000,
            pending_count: 0,
            reconciled: true,
            capabilities: ['spoken_confirm_v1', 'continuity', 'proactive'],
            continuation_id: 'vc_evict_2',
            playback_owner: true,
            playback_lease_generation: 3,
          })
        );
        sockets[1].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 2,
            speaker: 'assistant',
            span_id: 'cap_epoch2_reset',
            seq: 1,
            text: 'New epoch caption with reset generation.',
            final: true,
            playback_id: 'pb_epoch2_gen1',
            generation: 1,
          })
        );
        // 3. Ordinary reply caption bound via playbackMessageIds.
        sockets[1].receive(
          JSON.stringify({
            v: 1,
            type: 'playback.start',
            epoch: 2,
            playback_id: 'pb_reply_after',
            stream_id: 201,
            generation: 1,
            message_ids: ['msg_reply_after'],
            kind: 'reply',
            audio: defaultAudioFormat(),
            total_frames: 1,
            start_seq: 0,
          })
        );
        sockets[1].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 2,
            speaker: 'assistant',
            span_id: 'cap_reply_after',
            seq: 1,
            text: 'Ordinary reply caption.',
            final: true,
            playback_id: 'pb_reply_after',
            generation: 1,
          })
        );
        // 4. Voice-initiated triage caption with utterance_id.
        sockets[1].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 2,
            speaker: 'assistant',
            span_id: 'cap_triage_after',
            seq: 1,
            text: 'Voice-initiated triage answer.',
            final: true,
            playback_id: 'pb_triage_after',
            generation: 1,
            utterance_id: 'utt_triage_after',
          })
        );
        // 5. Receipt caption with request_id.
        sockets[1].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 2,
            speaker: 'assistant',
            span_id: 'cap_receipt_after',
            seq: 1,
            text: 'Sent to Build.',
            final: true,
            playback_id: 'pb_receipt_after',
            generation: 1,
            request_id: 'req_after',
          })
        );
        // 6. User caption.
        sockets[1].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 2,
            speaker: 'user',
            span_id: 'cap_user_after',
            seq: 1,
            text: 'What are my updates?',
            final: true,
            playback_id: 'pb_user_after',
            generation: 1,
          })
        );

        expect(controller.getState().captions.map((c) => c.spanId)).toEqual([
          'cap_above_wm',
          'cap_epoch2_reset',
          'cap_reply_after',
          'cap_triage_after',
          'cap_receipt_after',
          'cap_user_after',
        ]);
      } finally {
        controller.disconnect();
        controller.destroyForTests();
        resetVoiceProactiveStoreForTests();
      }
    });

    it('suppresses stale unrecognized playback-bound captions via activePlaybackGeneration alone when no eviction occurred while keeping active playback captions', async () => {
      resetVoiceProactiveStoreForTests();
      const { controller, sockets } = createHarness();
      try {
        void controller.connect();
        await vi.waitFor(() => expect(sockets.length).toBe(1));
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'session.ready',
            session_id: 'vs_actgen_1',
            epoch: 1,
            audio: defaultAudioFormat(),
            credit_window_frames: 12,
            idle_timeout_ms: 60000,
            pending_count: 0,
            reconciled: true,
            capabilities: ['spoken_confirm_v1', 'continuity', 'proactive'],
            continuation_id: 'vc_actgen_1',
            playback_owner: true,
            playback_lease_generation: 1,
          })
        );

        // Start a non-proactive playback at generation 5 (zero evictions, watermark remains null).
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'playback.start',
            epoch: 1,
            playback_id: 'pb_active_5',
            stream_id: 5,
            generation: 5,
            kind: 'receipt',
            audio: defaultAudioFormat(),
            total_frames: 1,
            start_seq: 0,
          })
        );

        // Stale unrecognized playback_id with generation < activePlaybackGeneration (2 < 5) must be suppressed.
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 1,
            speaker: 'assistant',
            span_id: 'cap_stale_unrecognized',
            seq: 1,
            text: 'Stale unrecognized playback caption.',
            final: true,
            playback_id: 'pb_stale_unrecognized',
            generation: 2,
          })
        );
        expect(controller.getState().captions).toEqual([]);

        // Current active playback caption (playback_id === activePlaybackId) passes through normally.
        sockets[0].receive(
          JSON.stringify({
            v: 1,
            type: 'caption.update',
            epoch: 1,
            speaker: 'assistant',
            span_id: 'cap_active_5',
            seq: 1,
            text: 'Current active playback caption.',
            final: true,
            playback_id: 'pb_active_5',
            generation: 5,
          })
        );
        expect(controller.getState().captions.map((c) => c.spanId)).toEqual(['cap_active_5']);
      } finally {
        controller.disconnect();
        controller.destroyForTests();
        resetVoiceProactiveStoreForTests();
      }
    });
  });
});
