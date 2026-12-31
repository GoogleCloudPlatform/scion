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

class FakeTrack {
  stopped = false;
  readyState = 'live';
  stop(): void {
    this.stopped = true;
    this.readyState = 'ended';
  }
  addEventListener(): void {}
  removeEventListener(): void {}
}

class FakeStream {
  tracks = [new FakeTrack()];
  getTracks(): FakeTrack[] {
    return this.tracks;
  }
  getAudioTracks(): FakeTrack[] {
    return this.tracks;
  }
}

interface EnqueuedFrame {
  generation: number;
  seq: number;
  bytes: number;
  fill: number;
}

class SyntheticAudioEngine {
  flushedMinGenerations: number[] = [];
  enqueuedFrames: EnqueuedFrame[] = [];
  renderedCallbacks = new Map<
    string,
    (
      generation: number,
      seq: number,
      queueDepth: number,
      meta?: { pcmBytes: number; nonzeroSamples: number }
    ) => void
  >();

  acquireMicrophone(): Promise<MediaStream> {
    return Promise.resolve(new FakeStream() as unknown as MediaStream);
  }
  stopMediaStream(stream: MediaStream | null): void {
    if (!stream) return;
    for (const t of stream.getTracks()) t.stop();
  }
  startCaptureWorklet(stream: MediaStream): Promise<{ stop: () => void }> {
    return Promise.resolve({
      stop: () => {
        this.stopMediaStream(stream);
      },
    });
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
      meta?: { pcmBytes: number; nonzeroSamples: number }
    ) => void
  ): Promise<void> {
    this.enqueuedFrames.push({
      generation,
      seq,
      bytes: pcm.byteLength,
      fill: pcm[0] ?? 0,
    });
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

class SyntheticSocket {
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

  receivePlaybackFrame(epoch: number, generation: number, seq: number, fill = 0x55): void {
    const payload = new Uint8Array(960);
    payload.fill(fill);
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

  sentJson(): Array<Record<string, unknown>> {
    return this.sent
      .filter((m): m is string => typeof m === 'string')
      .map((s) => JSON.parse(s) as Record<string, unknown>);
  }
}

describe('proactive_catchup_recap_v1 capability guard and playback invariants', () => {
  const controllers: VoiceController[] = [];

  beforeEach(() => {
    resetVoiceProactiveStoreForTests();
  });

  afterEach(() => {
    while (controllers.length > 0) {
      controllers.pop()!.destroyForTests();
    }
    resetVoiceProactiveStoreForTests();
  });

  async function createConnectedHarness(opts?: {
    subprotocol?: string;
    grantedCapabilities?: string[];
    deviceMuted?: boolean;
    sessionId?: string;
    epoch?: number;
  }) {
    const subprotocol = opts?.subprotocol ?? VOICE_WS_EXT_SUBPROTOCOL;
    const sockets: SyntheticSocket[] = [];
    const audio = new SyntheticAudioEngine();
    const controller = new VoiceController({
      audioEngine: audio as unknown as VoiceAudioEngine,
      wsOptions: {
        url: 'ws://localhost:8080/api/v1/voice/ws',
        wsFactory: (url, protocols) => {
          const list = Array.isArray(protocols) ? protocols : protocols ? [protocols] : [];
          const sock = new SyntheticSocket(url, list, subprotocol);
          sockets.push(sock);
          return sock as unknown as WebSocket;
        },
      },
    });
    controllers.push(controller);

    const connectPromise = controller.connect();
    const sock = sockets[0];
    sock.open();
    const hello = sock.sentJson().find((m) => m.type === 'session.hello');
    sock.receiveControl({
      type: 'session.ready',
      session_id: opts?.sessionId ?? 'vs_pcr_1',
      epoch: opts?.epoch ?? 1,
      audio: defaultAudioFormat(),
      credit_window_frames: 12,
      idle_timeout_ms: 60000,
      pending_count: 0,
      reconciled: true,
      capabilities: opts?.grantedCapabilities ?? [
        'spoken_confirm_v1',
        'proactive',
        'proactive_catchup_recap_v1',
      ],
      ...(opts?.deviceMuted !== undefined ? { device_muted: opts.deviceMuted } : {}),
    });
    await connectPromise;
    return { controller, audio, sockets, sock, hello };
  }

  function startRecapStream(
    sock: SyntheticSocket,
    opts?: {
      epoch?: number;
      generation?: number;
      playbackId?: string;
      captionText?: string;
      frames?: number;
      end?: boolean;
    }
  ): void {
    const epoch = opts?.epoch ?? 1;
    const generation = opts?.generation ?? 1;
    const playbackId = opts?.playbackId ?? `pb_recap_${generation}`;
    const frames = opts?.frames ?? 2;

    sock.receiveControl({
      type: 'playback.start',
      epoch,
      playback_id: playbackId,
      stream_id: 1,
      generation,
      kind: 'proactive_catchup_recap',
      audio: defaultAudioFormat(),
      start_seq: 0,
    });
    if (opts?.captionText) {
      sock.receiveControl({
        type: 'caption.update',
        epoch,
        speaker: 'assistant',
        span_id: `sp_${playbackId}`,
        text: opts.captionText,
        final: true,
        playback_id: playbackId,
        generation,
      });
    }
    for (let seq = 0; seq < frames; seq++) {
      sock.receivePlaybackFrame(epoch, generation, seq, 0x41 + generation);
    }
    if (opts?.end) {
      sock.receiveControl({
        type: 'playback.end',
        epoch,
        playback_id: playbackId,
        generation,
        reason: 'generated',
        last_sent_seq: frames - 1,
      });
    }
  }

  it('requests proactive_catchup_recap_v1 in session.hello.capabilities on scion.voice.v1.ext and omits it on non-ext fallback', async () => {
    const ext = await createConnectedHarness({ subprotocol: VOICE_WS_EXT_SUBPROTOCOL });
    expect(ext.hello?.capabilities).toContain('proactive');
    expect(ext.hello?.capabilities).toContain('proactive_catchup_recap_v1');

    const v1 = await createConnectedHarness({ subprotocol: 'scion.voice.v1' });
    expect(v1.hello?.capabilities).toContain('proactive');
    expect(v1.hello?.capabilities).not.toContain('proactive_catchup_recap_v1');
  });

  it('refuses unnegotiated proactive_catchup_recap and suppresses its captions (including late frames/captions after end) without affecting a healthy next turn', async () => {
    const { controller, audio, sock } = await createConnectedHarness({
      grantedCapabilities: ['spoken_confirm_v1', 'proactive'],
    });
    sock.sent = [];

    startRecapStream(sock, {
      generation: 1,
      playbackId: 'pb_unneg',
      captionText: 'DENIED_UNNEG_RECAP',
      frames: 2,
      end: true,
    });
    // Late caption and late audio frame arriving after playback.end for the rejected attempt.
    sock.receiveControl({
      type: 'caption.update',
      epoch: 1,
      speaker: 'assistant',
      span_id: 'sp_pb_unneg_late',
      seq: 2,
      text: 'LATE_DENIED_UNNEG_RECAP',
      final: true,
      playback_id: 'pb_unneg',
      generation: 1,
    });
    sock.receivePlaybackFrame(1, 1, 9, 0x99);

    expect(controller.getState().playbackActive).toBe(false);
    expect(audio.enqueuedFrames).toEqual([]);
    expect(audio.flushedMinGenerations).toContain(2);
    expect(
      controller
        .getState()
        .captions.some(
          (c) => c.text === 'DENIED_UNNEG_RECAP' || c.text === 'LATE_DENIED_UNNEG_RECAP'
        )
    ).toBe(false);
    const sent = sock.sentJson();
    expect(
      sent.filter(
        (m) =>
          m.type === 'session.cancel' &&
          m.generation === 1 &&
          m.playback_id === 'pb_unneg' &&
          m.reason === 'unsupported_capability'
      )
    ).toHaveLength(1);
    expect(sent.filter((m) => m.type === 'playback.ack')).toEqual([]);

    // Healthy next turn on the same epoch renders captions and plays normally.
    sock.receiveControl({
      type: 'caption.update',
      epoch: 1,
      speaker: 'user',
      span_id: 'sp_user_next',
      seq: 1,
      text: 'Status check',
      final: true,
    });
    sock.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_healthy_next',
      stream_id: 2,
      generation: 2,
      kind: 'reply',
      message_ids: ['msg_healthy_1'],
      audio: defaultAudioFormat(),
      start_seq: 0,
    });
    sock.receiveControl({
      type: 'caption.update',
      epoch: 1,
      speaker: 'assistant',
      span_id: 'sp_healthy_next',
      seq: 1,
      text: 'All builds are green.',
      final: true,
      playback_id: 'pb_healthy_next',
      generation: 2,
    });
    sock.receivePlaybackFrame(1, 2, 0, 0x22);
    sock.receiveControl({
      type: 'playback.end',
      epoch: 1,
      playback_id: 'pb_healthy_next',
      generation: 2,
      reason: 'generated',
      last_sent_seq: 0,
    });

    expect(controller.getState().playbackActive).toBe(true);
    expect(audio.enqueuedFrames.map((f) => f.generation)).toEqual([2]);
    expect(controller.getState().captions.some((c) => c.text === 'Status check')).toBe(true);
    expect(controller.getState().captions.some((c) => c.text === 'All builds are green.')).toBe(
      true
    );
    audio.renderFrame(2, 0);
    expect(controller.getState().playbackActive).toBe(false);
    expect(
      sock
        .sentJson()
        .filter(
          (m) =>
            m.type === 'playback.ack' &&
            m.playback_id === 'pb_healthy_next' &&
            m.status === 'completed'
        )
    ).toHaveLength(1);
  });

  it('refuses proactive_catchup_recap when negotiated on legacy subprotocol or without proactive', async () => {
    const legacy = await createConnectedHarness({
      subprotocol: 'scion.voice.v1',
      grantedCapabilities: ['proactive', 'proactive_catchup_recap_v1'],
    });
    legacy.sock.sent = [];
    startRecapStream(legacy.sock, {
      generation: 1,
      playbackId: 'pb_legacy',
      captionText: 'DENIED_LEGACY_RECAP',
      frames: 2,
    });
    expect(legacy.controller.getState().playbackActive).toBe(false);
    expect(legacy.audio.enqueuedFrames).toEqual([]);
    expect(
      legacy.controller.getState().captions.some((c) => c.text === 'DENIED_LEGACY_RECAP')
    ).toBe(false);
    expect(
      legacy.sock
        .sentJson()
        .filter((m) => m.type === 'session.cancel' && m.reason === 'unsupported_capability')
    ).toHaveLength(1);

    const noProactive = await createConnectedHarness({
      subprotocol: VOICE_WS_EXT_SUBPROTOCOL,
      grantedCapabilities: ['proactive_catchup_recap_v1'],
    });
    noProactive.sock.sent = [];
    startRecapStream(noProactive.sock, {
      generation: 1,
      playbackId: 'pb_nopro',
      captionText: 'DENIED_NOPRO_RECAP',
      frames: 2,
    });
    expect(noProactive.controller.getState().playbackActive).toBe(false);
    expect(noProactive.audio.enqueuedFrames).toEqual([]);
    expect(
      noProactive.controller.getState().captions.some((c) => c.text === 'DENIED_NOPRO_RECAP')
    ).toBe(false);
    expect(
      noProactive.sock
        .sentJson()
        .filter((m) => m.type === 'session.cancel' && m.reason === 'unsupported_capability')
    ).toHaveLength(1);
  });

  it('revokes capability immediately on resume/reconnect when server drops the grant and preserves a healthy next turn', async () => {
    const { controller, audio, sockets, sock } = await createConnectedHarness({
      sessionId: 'vs_resume_1',
      epoch: 1,
      grantedCapabilities: ['spoken_confirm_v1', 'proactive', 'proactive_catchup_recap_v1'],
    });

    // Epoch 1: granted -> plays normally.
    startRecapStream(sock, {
      epoch: 1,
      generation: 1,
      playbackId: 'pb_ep1',
      captionText: 'Epoch 1 granted recap.',
      frames: 1,
      end: true,
    });
    expect(controller.getState().playbackActive).toBe(true);
    expect(audio.enqueuedFrames).toHaveLength(1);
    expect(controller.getState().captions.some((c) => c.text === 'Epoch 1 granted recap.')).toBe(
      true
    );
    audio.renderFrame(1, 0);
    expect(controller.getState().playbackActive).toBe(false);

    // Drop transport and resume same session on epoch 2 WITHOUT proactive_catchup_recap_v1.
    sock.close(1006, 'network_drop');
    audio.enqueuedFrames = [];
    const reconnectPromise = controller.connect();
    const sock2 = sockets[1];
    sock2.open();
    sock2.receiveControl({
      type: 'session.ready',
      session_id: 'vs_resume_1',
      epoch: 2,
      audio: defaultAudioFormat(),
      credit_window_frames: 12,
      idle_timeout_ms: 60000,
      pending_count: 0,
      reconciled: true,
      capabilities: ['spoken_confirm_v1', 'proactive'],
    });
    await reconnectPromise;
    sock2.sent = [];

    startRecapStream(sock2, {
      epoch: 2,
      generation: 2,
      playbackId: 'pb_ep2_revoked',
      captionText: 'REVOKED_ON_RESUME',
      frames: 2,
      end: true,
    });
    // Late caption & frame after end on epoch 2 for the rejected recap.
    sock2.receiveControl({
      type: 'caption.update',
      epoch: 2,
      speaker: 'assistant',
      span_id: 'sp_pb_ep2_revoked_late',
      seq: 2,
      text: 'LATE_REVOKED_ON_RESUME',
      final: true,
      playback_id: 'pb_ep2_revoked',
      generation: 2,
    });
    sock2.receivePlaybackFrame(2, 2, 7, 0x88);

    expect(controller.getState().playbackActive).toBe(false);
    expect(audio.enqueuedFrames).toEqual([]);
    expect(
      controller
        .getState()
        .captions.some((c) => c.text === 'REVOKED_ON_RESUME' || c.text === 'LATE_REVOKED_ON_RESUME')
    ).toBe(false);
    expect(
      sock2
        .sentJson()
        .filter(
          (m) =>
            m.type === 'session.cancel' &&
            m.generation === 2 &&
            m.playback_id === 'pb_ep2_revoked' &&
            m.reason === 'unsupported_capability'
        )
    ).toHaveLength(1);
    expect(sock2.sentJson().filter((m) => m.type === 'playback.ack')).toEqual([]);

    // Healthy next turn on epoch 2 works normally.
    sock2.receiveControl({
      type: 'playback.start',
      epoch: 2,
      playback_id: 'pb_ep2_healthy',
      stream_id: 2,
      generation: 3,
      kind: 'reply',
      message_ids: ['msg_ep2_1'],
      audio: defaultAudioFormat(),
      start_seq: 0,
    });
    sock2.receiveControl({
      type: 'caption.update',
      epoch: 2,
      speaker: 'assistant',
      span_id: 'sp_ep2_healthy',
      seq: 1,
      text: 'Epoch 2 healthy reply.',
      final: true,
      playback_id: 'pb_ep2_healthy',
      generation: 3,
    });
    sock2.receivePlaybackFrame(2, 3, 0, 0x33);
    sock2.receiveControl({
      type: 'playback.end',
      epoch: 2,
      playback_id: 'pb_ep2_healthy',
      generation: 3,
      reason: 'generated',
      last_sent_seq: 0,
    });

    expect(controller.getState().playbackActive).toBe(true);
    expect(audio.enqueuedFrames.map((f) => f.generation)).toEqual([3]);
    expect(controller.getState().captions.some((c) => c.text === 'Epoch 2 healthy reply.')).toBe(
      true
    );
    audio.renderFrame(3, 0);
    expect(controller.getState().playbackActive).toBe(false);
    expect(
      sock2
        .sentJson()
        .filter(
          (m) =>
            m.type === 'playback.ack' &&
            m.playback_id === 'pb_ep2_healthy' &&
            m.status === 'completed'
        )
    ).toHaveLength(1);
  });

  it('cancels muted proactive_catchup_recap starts before enqueue (preserving user mute caption policy) and plays truthfully when unmuted', async () => {
    // Muted device with negotiated capability: audio cancelled before enqueue; user mute caption policy preserved.
    const muted = await createConnectedHarness({ deviceMuted: true });
    expect(getVoiceProactiveStore().getState().muted).toBe(true);
    muted.sock.sent = [];

    startRecapStream(muted.sock, {
      generation: 1,
      playbackId: 'pb_muted_recap',
      captionText: 'Muted device negotiated recap caption.',
      frames: 2,
      end: true,
    });

    expect(muted.controller.getState().playbackActive).toBe(false);
    expect(muted.audio.enqueuedFrames).toEqual([]);
    expect(muted.audio.flushedMinGenerations).toContain(2);
    expect(
      muted.controller
        .getState()
        .captions.some((c) => c.text === 'Muted device negotiated recap caption.')
    ).toBe(true);
    expect(
      muted.sock
        .sentJson()
        .filter(
          (m) =>
            m.type === 'session.cancel' &&
            m.generation === 1 &&
            m.playback_id === 'pb_muted_recap' &&
            m.reason === 'device_muted'
        )
    ).toHaveLength(1);
    expect(muted.sock.sentJson().filter((m) => m.type === 'playback.ack')).toEqual([]);

    // Unmuted control: plays truthfully with Spoken == Caption and completes cleanly.
    resetVoiceProactiveStoreForTests();
    const open = await createConnectedHarness({ deviceMuted: false });
    expect(getVoiceProactiveStore().getState().muted).toBe(false);
    open.sock.sent = [];
    const recapText = 'You have 2 updates: scout finished the build and iris needs a decision.';

    startRecapStream(open.sock, {
      generation: 1,
      playbackId: 'pb_open_recap',
      captionText: recapText,
      frames: 2,
      end: true,
    });

    expect(open.controller.getState().playbackActive).toBe(true);
    expect(open.audio.enqueuedFrames.map((f) => f.seq)).toEqual([0, 1]);
    expect(open.controller.getState().captions.some((c) => c.text === recapText)).toBe(true);
    open.audio.renderFrame(1, 0, 1);
    open.audio.renderFrame(1, 1, 0);

    expect(open.controller.getState().playbackActive).toBe(false);
    expect(
      open.sock
        .sentJson()
        .filter(
          (m) =>
            m.type === 'playback.ack' &&
            m.playback_id === 'pb_open_recap' &&
            m.status === 'completed'
        )
    ).toHaveLength(1);
    expect(open.sock.sentJson().filter((m) => m.type === 'session.cancel')).toEqual([]);
  });

  it('flushes active proactive_catchup_recap on midstream mute and drops trailing frames', async () => {
    const { controller, audio, sock } = await createConnectedHarness({ deviceMuted: false });
    sock.sent = [];

    startRecapStream(sock, { generation: 1, playbackId: 'pb_midmute', frames: 1 });
    expect(controller.getState().playbackActive).toBe(true);
    expect(audio.enqueuedFrames).toHaveLength(1);

    // Midstream mute flips local store state and triggers device_muted flush.
    getVoiceProactiveStore().applyDevicePermissionFromServer(
      {
        owner_user_id: 'user_test',
        installation_id: getVoiceProactiveStore().getState().installationId,
        device_label: 'Test Browser',
        allow_announcements: true,
        muted: true,
        revision: 1,
      },
      false
    );
    // Trailing frame arrives while muted (covers non-singleton controller instances as well).
    sock.receivePlaybackFrame(1, 1, 1, 0x77);

    expect(controller.getState().playbackActive).toBe(false);
    expect(audio.enqueuedFrames).toHaveLength(1);
    expect(audio.flushedMinGenerations).toContain(2);
    const sent = sock.sentJson();
    expect(
      sent.filter(
        (m) =>
          m.type === 'playback.ack' && m.playback_id === 'pb_midmute' && m.status === 'interrupted'
      )
    ).toHaveLength(1);
    expect(
      sent.filter(
        (m) =>
          m.type === 'session.cancel' &&
          m.generation === 1 &&
          m.playback_id === 'pb_midmute' &&
          m.reason === 'device_muted'
      )
    ).toHaveLength(1);
  });

  it('preserves explicit Stop, barge-in, stale-generation fencing, zero card credit, and zero reconnect replay', async () => {
    // 1. Explicit Stop
    const stopH = await createConnectedHarness({ deviceMuted: false });
    stopH.sock.sent = [];
    startRecapStream(stopH.sock, { generation: 1, playbackId: 'pb_stop', frames: 1 });
    expect(stopH.controller.getState().playbackActive).toBe(true);
    stopH.controller.stopPlayback('user_stop');
    stopH.sock.receivePlaybackFrame(1, 1, 1);

    expect(stopH.controller.getState().playbackActive).toBe(false);
    expect(stopH.audio.enqueuedFrames).toHaveLength(1);
    expect(stopH.audio.flushedMinGenerations).toContain(2);
    expect(
      stopH.sock
        .sentJson()
        .filter(
          (m) =>
            m.type === 'session.cancel' && m.playback_id === 'pb_stop' && m.reason === 'user_stop'
        )
    ).toHaveLength(1);
    expect(
      stopH.sock
        .sentJson()
        .filter(
          (m) =>
            m.type === 'playback.ack' && m.playback_id === 'pb_stop' && m.status === 'interrupted'
        )
    ).toHaveLength(1);

    // 2. Barge-in via toggleTalk
    const bargeH = await createConnectedHarness({ deviceMuted: false });
    bargeH.sock.sent = [];
    startRecapStream(bargeH.sock, { generation: 1, playbackId: 'pb_barge', frames: 1 });
    expect(bargeH.controller.getState().playbackActive).toBe(true);
    await bargeH.controller.toggleTalk();
    bargeH.sock.receivePlaybackFrame(1, 1, 1);

    expect(bargeH.controller.getState().playbackActive).toBe(false);
    expect(bargeH.audio.enqueuedFrames).toHaveLength(1);
    expect(
      bargeH.sock
        .sentJson()
        .filter(
          (m) =>
            m.type === 'playback.ack' && m.playback_id === 'pb_barge' && m.status === 'interrupted'
        )
    ).toHaveLength(1);
    expect(
      bargeH.sock
        .sentJson()
        .filter((m) => m.type === 'session.cancel' && m.playback_id === 'pb_barge')
    ).toHaveLength(1);

    // 3. Stale-generation ACK fencing
    const fenceH = await createConnectedHarness({ deviceMuted: false });
    fenceH.sock.sent = [];
    startRecapStream(fenceH.sock, { generation: 1, playbackId: 'pb_g1', frames: 1 });
    startRecapStream(fenceH.sock, { generation: 2, playbackId: 'pb_g2', frames: 1, end: true });
    // Late rendered callback & late playback.end for superseded gen 1 must emit zero ACKs.
    fenceH.audio.renderFrame(1, 0);
    fenceH.sock.receiveControl({
      type: 'playback.end',
      epoch: 1,
      playback_id: 'pb_g1',
      generation: 1,
      reason: 'generated',
      last_sent_seq: 0,
    });
    expect(
      fenceH.sock.sentJson().filter((m) => m.type === 'playback.ack' && m.playback_id === 'pb_g1')
    ).toEqual([]);
    fenceH.audio.renderFrame(2, 0);
    expect(
      fenceH.sock
        .sentJson()
        .filter(
          (m) => m.type === 'playback.ack' && m.playback_id === 'pb_g2' && m.status === 'completed'
        )
    ).toHaveLength(1);

    // 4. Zero individual card playing/played credit
    const creditH = await createConnectedHarness({ deviceMuted: false });
    const observedProactivePlayingIds: Array<readonly string[]> = [];
    const observedReplyPlayingIds: Array<readonly string[]> = [];
    const unsubscribe = creditH.controller.subscribe((st) => {
      observedProactivePlayingIds.push([...(st.activeProactivePlaybackUpdateIds ?? [])]);
      observedReplyPlayingIds.push([...(st.activeReplyPlaybackMessageIds ?? [])]);
    });
    creditH.sock.sent = [];
    startRecapStream(creditH.sock, {
      generation: 1,
      playbackId: 'pb_credit',
      captionText: 'Grouped recap of 3 updates.',
      frames: 1,
      end: true,
    });
    creditH.audio.renderFrame(1, 0);
    unsubscribe();
    expect(observedProactivePlayingIds.every((ids) => ids.length === 0)).toBe(true);
    expect(observedReplyPlayingIds.every((ids) => ids.length === 0)).toBe(true);
    expect(creditH.controller.getState().cardPlayStates).toEqual({});
    expect(creditH.controller.getState().catchupRecap).toBeNull();
    const acks = creditH.sock.sentJson().filter((m) => m.type === 'playback.ack');
    expect(acks).toHaveLength(1);
    expect(acks[0]).toMatchObject({ playback_id: 'pb_credit', status: 'completed' });

    // 5. Zero reconnect replay
    const reconnH = await createConnectedHarness({ sessionId: 'vs_reconn_1', epoch: 1 });
    startRecapStream(reconnH.sock, { epoch: 1, generation: 1, playbackId: 'pb_drop', frames: 1 });
    expect(reconnH.controller.getState().playbackActive).toBe(true);
    reconnH.sock.close(1006, 'drop');
    expect(reconnH.controller.getState().playbackActive).toBe(false);

    const pReconn = reconnH.controller.connect();
    const sock2 = reconnH.sockets[1];
    sock2.open();
    const resumeHello = sock2.sentJson().find((m) => m.type === 'session.hello') as
      | { cursor?: { completed_ids?: string[] } }
      | undefined;
    expect(resumeHello?.cursor?.completed_ids).toBeUndefined();
    sock2.receiveControl({
      type: 'session.ready',
      session_id: 'vs_reconn_1',
      epoch: 2,
      audio: defaultAudioFormat(),
      credit_window_frames: 12,
      idle_timeout_ms: 60000,
      pending_count: 0,
      reconciled: true,
      capabilities: ['spoken_confirm_v1', 'proactive', 'proactive_catchup_recap_v1'],
    });
    await pReconn;
    expect(reconnH.controller.getState().playbackActive).toBe(false);
    const framesBefore = reconnH.audio.enqueuedFrames.length;
    sock2.receivePlaybackFrame(1, 1, 1); // stale epoch 1 frame dropped
    expect(reconnH.audio.enqueuedFrames.length).toBe(framesBefore);
  });

  it('cancels automatic reply when muted while preserving intentional manual reply playback even when muted or recap token not granted', async () => {
    const { controller, audio, sock } = await createConnectedHarness({
      grantedCapabilities: ['spoken_confirm_v1', 'proactive'],
      deviceMuted: true,
    });
    sock.sent = [];

    // Automatic reply (no attempt_id / no manual card selection) is cancelled while muted.
    sock.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_reply_auto',
      stream_id: 1,
      generation: 1,
      kind: 'reply',
      message_ids: ['msg_auto'],
      audio: defaultAudioFormat(),
      start_seq: 0,
    });
    sock.receivePlaybackFrame(1, 1, 0, 0x33);
    expect(controller.getState().playbackActive).toBe(false);
    expect(audio.enqueuedFrames).toHaveLength(0);
    expect(
      sock
        .sentJson()
        .filter(
          (m) =>
            m.type === 'session.cancel' &&
            m.playback_id === 'pb_reply_auto' &&
            m.reason === 'device_muted'
        )
    ).toHaveLength(1);

    sock.sent = [];

    // Intentional manual reply (Hub user_initiated: true + attempt_id) still plays and completes
    // even when muted and proactive_catchup_recap_v1 is not granted.
    sock.receiveControl({
      type: 'playback.start',
      epoch: 1,
      playback_id: 'pb_reply_1',
      stream_id: 2,
      generation: 2,
      kind: 'reply',
      attempt_id: 'att_manual_1',
      user_initiated: true,
      message_ids: ['msg_1'],
      audio: defaultAudioFormat(),
      start_seq: 0,
    });
    sock.receivePlaybackFrame(1, 2, 0, 0x33);
    sock.receiveControl({
      type: 'playback.end',
      epoch: 1,
      playback_id: 'pb_reply_1',
      generation: 2,
      reason: 'generated',
      last_sent_seq: 0,
    });

    expect(controller.getState().playbackActive).toBe(true);
    expect(audio.enqueuedFrames).toHaveLength(1);
    audio.renderFrame(2, 0);
    expect(controller.getState().playbackActive).toBe(false);
    expect(
      sock
        .sentJson()
        .filter(
          (m) =>
            m.type === 'playback.ack' && m.playback_id === 'pb_reply_1' && m.status === 'completed'
        )
    ).toHaveLength(1);
    expect(sock.sentJson().filter((m) => m.type === 'session.cancel')).toEqual([]);
  });
});
