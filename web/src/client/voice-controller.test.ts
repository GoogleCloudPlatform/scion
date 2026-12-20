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

import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  FrameKind,
  defaultAudioFormat,
  encodeAudioFrame,
  type AudioFormat,
} from './voice-protocol.js';
import {
  VoiceAudioError,
  type VoiceAudioCaptureSession,
  type VoiceAudioEngine,
} from './voice-audio.js';
import { VoiceController, getVoiceController } from './voice-controller.js';
import {
  loadVoiceController,
  resetVoiceLoaderForTests,
  teardownVoiceControllerIfLoaded,
  type VoiceControllerModule,
} from './voice-controller-loader.js';
import { requestVoiceMicOff } from './voice-events.js';

class FakeMediaStreamTrack {
  stopped = false;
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
  disposed = false;
  emitPcm: ((pcm: Uint8Array) => void) | null = null;
  renderedCallback: ((generation: number, seq: number) => void) | null = null;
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
    onPcmFrame: (pcm: Uint8Array) => void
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
    onRendered: (generation: number, seq: number) => void
  ): Promise<void> {
    this.enqueuedFrames.push({ generation, seq });
    this.renderedCallback = onRendered;
    return Promise.resolve();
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

  completeHandshake(epoch = 1, sessionId = 'vs_sim_1'): void {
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

  function createHarness() {
    const audio = new FakeAudioEngine();
    const sockets: MockSocket[] = [];
    const controller = new VoiceController({
      audioEngine: audio,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: () => {
          const s = new MockSocket();
          sockets.push(s);
          queueMicrotask(() => s.completeHandshake());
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
});
