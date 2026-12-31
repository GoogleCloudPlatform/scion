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
  BrowserVoiceAudioEngine,
  PLAYBACK_RESUME_TIMEOUT_MS,
  VoiceAudioError,
  type VoiceAudioEngine,
  type VoicePlaybackRenderedMeta,
} from './voice-audio.js';
import { VoiceController } from './voice-controller.js';
import {
  defaultAudioFormat,
  encodeAudioFrame,
  FrameFlags,
  FrameKind,
  VOICE_PROTOCOL_VERSION,
} from './voice-protocol.js';
import { RecordingSocket } from './testing/voice-fakes.js';

function setVisibility(state: 'visible' | 'hidden'): void {
  Object.defineProperty(document, 'visibilityState', {
    configurable: true,
    value: state,
  });
  document.dispatchEvent(new Event('visibilitychange'));
}

function sendPlaybackStart(
  sock: RecordingSocket,
  opts: {
    epoch?: number;
    playbackId: string;
    generation: number;
    kind: string;
    startSeq?: number;
    messageIds?: string[];
  }
): void {
  sock.receive(
    JSON.stringify({
      v: VOICE_PROTOCOL_VERSION,
      type: 'playback.start',
      epoch: opts.epoch ?? 1,
      playback_id: opts.playbackId,
      stream_id: 1,
      generation: opts.generation,
      kind: opts.kind,
      audio: defaultAudioFormat(),
      start_seq: opts.startSeq ?? 0,
      ...(opts.messageIds ? { message_ids: opts.messageIds } : {}),
    })
  );
}

function sendPlaybackFrame(
  sock: RecordingSocket,
  opts: { epoch?: number; generation: number; seq: number; isCue?: boolean }
): void {
  const buf = encodeAudioFrame({
    version: VOICE_PROTOCOL_VERSION,
    kind: FrameKind.Playback,
    flags: opts.isCue ? FrameFlags.Cue : FrameFlags.None,
    streamId: 1,
    epoch: opts.epoch ?? 1,
    generation: opts.generation,
    sequence: opts.seq,
    payload: new Uint8Array(960),
  });
  sock.onmessage?.({ data: buf } as MessageEvent);
}

function sendPlaybackEnd(
  sock: RecordingSocket,
  opts: {
    epoch?: number;
    playbackId: string;
    generation: number;
    reason?: 'generated' | 'cancelled' | 'interrupted' | 'error';
    lastSentSeq: number;
  }
): void {
  sock.receive(
    JSON.stringify({
      v: VOICE_PROTOCOL_VERSION,
      type: 'playback.end',
      epoch: opts.epoch ?? 1,
      playback_id: opts.playbackId,
      generation: opts.generation,
      reason: opts.reason ?? 'generated',
      last_sent_seq: opts.lastSentSeq,
    })
  );
}

class ControllableOutputAudioEngine implements VoiceAudioEngine {
  outputRunning = true;
  resumeResult: () => Promise<boolean> = () => Promise.resolve(this.outputRunning);
  enqueueImpl: ((generation: number, seq: number) => Promise<void>) | null = null;
  enqueued: Array<{ generation: number; seq: number }> = [];
  flushedMinGenerations: number[] = [];
  unlockCalls = 0;
  resumeCalls = 0;
  renderedCallback:
    | ((
        generation: number,
        seq: number,
        queueDepth?: number,
        meta?: VoicePlaybackRenderedMeta
      ) => void)
    | null = null;
  interruptionListener: (() => void) | null = null;

  acquireMicrophone(): Promise<MediaStream> {
    return Promise.reject(new Error('not used'));
  }
  stopMediaStream(): void {}
  startCaptureWorklet(): Promise<{ stop: () => void }> {
    return Promise.reject(new Error('not used'));
  }
  enqueuePlaybackFrame(
    generation: number,
    seq: number,
    _pcm: Uint8Array,
    _format: ReturnType<typeof defaultAudioFormat>,
    onRendered: (
      generation: number,
      seq: number,
      queueDepth?: number,
      meta?: VoicePlaybackRenderedMeta
    ) => void
  ): Promise<void> {
    this.renderedCallback = onRendered;
    if (this.enqueueImpl) {
      return this.enqueueImpl(generation, seq);
    }
    if (!this.outputRunning) {
      return Promise.reject(
        new VoiceAudioError(
          'output_suspended',
          'Audio playback is paused or blocked by the browser. Tap to resume audio.'
        )
      );
    }
    this.enqueued.push({ generation, seq });
    return Promise.resolve();
  }
  unlockPlayback(): void {
    this.unlockCalls++;
  }
  resumePlaybackOutput(): Promise<boolean> {
    this.resumeCalls++;
    return this.resumeResult();
  }
  isOutputRunning(): boolean {
    return this.outputRunning;
  }
  setOutputInterruptionListener(listener: (() => void) | null): void {
    this.interruptionListener = listener;
  }
  flushPlayback(minGeneration: number): void {
    this.flushedMinGenerations.push(minGeneration);
  }
  dispose(): void {}
}

function createHarness(audio: VoiceAudioEngine = new ControllableOutputAudioEngine()) {
  const sockets: RecordingSocket[] = [];
  const controller = new VoiceController({
    audioEngine: audio,
    autoTurnsEnabled: () => false,
    wsOptions: {
      url: 'ws://localhost:8080/api/v1/voice/ws',
      wsFactory: () => {
        const s = new RecordingSocket();
        sockets.push(s);
        return s as unknown as WebSocket;
      },
    },
  });
  return { controller, audio, sockets, socket: () => sockets[sockets.length - 1] };
}

async function connectReady(
  h: ReturnType<typeof createHarness>,
  opts: { claimPlayback?: boolean; capabilities?: string[] } = {}
): Promise<RecordingSocket> {
  const p = h.controller.connect(
    opts.claimPlayback !== undefined ? { claimPlayback: opts.claimPlayback } : {}
  );
  const sock = h.socket();
  (sock as unknown as { protocol: string }).protocol = 'scion.voice.v1.ext';
  sock.readyState = RecordingSocket.OPEN;
  sock.onopen?.(new Event('open'));
  sock.receive(
    JSON.stringify({
      v: VOICE_PROTOCOL_VERSION,
      type: 'session.ready',
      capabilities: opts.capabilities ?? [
        'continuity',
        'proactive',
        'proactive_catchup_recap_v1',
        'app_readiness_v1',
      ],
      session_id: 'vs_out_1',
      epoch: 1,
      audio: defaultAudioFormat(),
      credit_window_frames: 64,
      idle_timeout_ms: 60_000,
      pending_count: 0,
      reconciled: true,
      playback_owner: true,
      playback_lease_generation: 1,
    })
  );
  await p;
  return sock;
}

describe('VoiceController web output recovery (ptone/scion#13357)', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-12-31T00:00:00.000Z'));
    setVisibility('visible');
  });

  afterEach(() => {
    setVisibility('visible');
    vi.useRealTimers();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('REPRO-1: bounds stalled kind=cue (0 frames and buffered silence), fences late frames, and grants zero played credit', async () => {
    const audio = new ControllableOutputAudioEngine();
    const h = createHarness(audio);
    try {
      const sock = await connectReady(h, { claimPlayback: true });

      // 0-frame cue stall settles at 10s (never stays stuck forever).
      sendPlaybackStart(sock, { playbackId: 'pb_cue_0', generation: 1, kind: 'cue' });
      expect(h.controller.getState().playbackActive).toBe(true);

      await vi.advanceTimersByTimeAsync(9_999);
      expect(h.controller.getState().playbackActive).toBe(true);
      await vi.advanceTimersByTimeAsync(1);
      expect(h.controller.getState().playbackActive).toBe(false);
      expect(audio.flushedMinGenerations).toContain(2);
      expect(sock.controls('session.cancel')).toEqual([
        expect.objectContaining({
          playback_id: 'pb_cue_0',
          generation: 1,
          reason: 'playback_send_stalled',
        }),
      ]);
      expect(sock.controls('playback.ack').filter((a) => a.status === 'completed')).toHaveLength(0);

      // Late frame for fenced generation 1 is dropped silently.
      const enqueuedBefore = audio.enqueued.length;
      sendPlaybackFrame(sock, { generation: 1, seq: 0, isCue: true });
      expect(audio.enqueued.length).toBe(enqueuedBefore);
      expect(h.controller.getState().playbackActive).toBe(false);
      expect(h.controller.playbackFrameCountersSnapshot().renderedPcmFrames).toBe(0);
    } finally {
      h.controller.destroyForTests();
    }
  });

  it('REPRO-2A/2B: refuses optimistic audioReady when AudioContext stays suspended, cleans up with late-frame fence, and succeeds on one user-initiated retry', async () => {
    const audio = new ControllableOutputAudioEngine();
    audio.outputRunning = false;
    // First attempt: resume() hangs beyond PLAYBACK_RESUME_TIMEOUT_MS.
    audio.resumeResult = () => new Promise<boolean>(() => {});

    const h = createHarness(audio);
    try {
      const sock = await connectReady(h, { claimPlayback: true });

      // Hello must NOT claim playback or report audio_ready=true while AudioContext is suspended.
      expect(sock.helloMessages).toHaveLength(1);
      expect(sock.helloMessages[0].claim_playback).toBeUndefined();
      expect(sock.helloMessages[0].audio_ready).toBeUndefined();

      // Visibility bounce hidden -> visible while still suspended must NOT report audio_ready=true.
      setVisibility('hidden');
      setVisibility('visible');
      const visActivities = sock.controls('activity.update');
      expect(visActivities.some((a) => a.audio_ready === true)).toBe(false);

      // Bounded resume verification times out cleanly and keeps audio_ready=false.
      await vi.advanceTimersByTimeAsync(PLAYBACK_RESUME_TIMEOUT_MS + 10);
      expect(sock.controls('activity.update').some((a) => a.audio_ready === true)).toBe(false);

      // If a playback stream arrives while output is still suspended, enqueue rejects cleanly:
      // Stop hides (playbackActive=false), gen+1 is fenced, late frames are dropped, 0 played credit.
      sendPlaybackStart(sock, {
        playbackId: 'pb_recap_susp',
        generation: 1,
        kind: 'catchup_recap',
      });
      expect(h.controller.getState().playbackActive).toBe(true);
      sendPlaybackFrame(sock, { generation: 1, seq: 0 });
      await vi.advanceTimersByTimeAsync(0);

      expect(h.controller.getState().playbackActive).toBe(false);
      expect(audio.flushedMinGenerations).toContain(2);
      expect(sock.controls('playback.ack')).toEqual([
        expect.objectContaining({
          playback_id: 'pb_recap_susp',
          generation: 1,
          status: 'interrupted',
        }),
      ]);
      expect(sock.controls('session.cancel')).toEqual([
        expect.objectContaining({
          playback_id: 'pb_recap_susp',
          generation: 1,
          reason: 'playback_error',
        }),
      ]);
      expect(sock.controls('playback.ack').filter((a) => a.status === 'completed')).toHaveLength(0);
      expect(h.controller.playbackFrameCountersSnapshot().renderedPcmFrames).toBe(0);

      // Late frame for fenced gen 1 is dropped silently.
      sendPlaybackFrame(sock, { generation: 1, seq: 1 });
      expect(audio.enqueued).toHaveLength(0);

      // One user-initiated retry (claimPlayback) after output becomes resumable succeeds cleanly.
      sock.sent.length = 0;
      audio.resumeResult = () => {
        audio.outputRunning = true;
        return Promise.resolve(true);
      };
      h.controller.claimPlayback();
      await vi.advanceTimersByTimeAsync(1);
      await Promise.resolve();

      expect(
        sock.controls('activity.update').some((a) => a.visible === true && a.audio_ready === true)
      ).toBe(true);
      expect(sock.controls('playback.claim')).toHaveLength(1);

      sendPlaybackStart(sock, {
        playbackId: 'pb_retry_ok',
        generation: 2,
        kind: 'catchup_recap',
      });
      sendPlaybackFrame(sock, { generation: 2, seq: 0 });
      sendPlaybackEnd(sock, {
        playbackId: 'pb_retry_ok',
        generation: 2,
        reason: 'generated',
        lastSentSeq: 0,
      });
      await vi.advanceTimersByTimeAsync(0);
      expect(audio.enqueued).toEqual([{ generation: 2, seq: 0 }]);

      audio.renderedCallback?.(2, 0, 0, { consumed: true, nonzero: true, isCue: false });
      expect(h.controller.getState().playbackActive).toBe(false);
      expect(h.controller.getState().error).toBeNull();
      expect(h.controller.playbackFrameCountersSnapshot().renderedPcmFrames).toBe(1);
      expect(
        sock
          .controls('playback.ack')
          .some((a) => a.playback_id === 'pb_retry_ok' && a.status === 'completed')
      ).toBe(true);
    } finally {
      h.controller.destroyForTests();
    }
  });

  it('REPRO-2A/2B end-to-end with BrowserVoiceAudioEngine: suspended AudioContext never posts to worklet and recovers on retry', async () => {
    const postedFrames: unknown[] = [];
    class FakeWorkletNode {
      port = {
        onmessage: null as unknown,
        postMessage: (msg: unknown) => {
          postedFrames.push(msg);
        },
      };
      connect = vi.fn();
      disconnect = vi.fn();
    }
    let allowResume = false;
    class FakeAudioContext {
      state: AudioContextState = 'suspended';
      destination = {};
      audioWorklet = { addModule: vi.fn().mockResolvedValue(undefined) };
      resume(): Promise<void> {
        if (!allowResume) {
          // Resolves while remaining 'suspended' (REPRO-2B)
          return Promise.resolve();
        }
        this.state = 'running';
        return Promise.resolve();
      }
      close(): Promise<void> {
        this.state = 'closed';
        return Promise.resolve();
      }
    }
    vi.stubGlobal('AudioContext', FakeAudioContext);
    vi.stubGlobal('AudioWorkletNode', FakeWorkletNode);

    const engine = new BrowserVoiceAudioEngine();
    const h = createHarness(engine);
    try {
      const sock = await connectReady(h, { claimPlayback: true });
      sendPlaybackStart(sock, {
        playbackId: 'pb_browser_susp',
        generation: 1,
        kind: 'proactive_digest',
      });
      sendPlaybackFrame(sock, { generation: 1, seq: 0 });
      await vi.advanceTimersByTimeAsync(0);

      expect(postedFrames).toHaveLength(0);
      expect(h.controller.getState().playbackActive).toBe(false);
      expect(sock.controls('session.cancel')).toEqual([
        expect.objectContaining({
          playback_id: 'pb_browser_susp',
          generation: 1,
          reason: 'playback_error',
        }),
      ]);

      // One user-initiated retry after browser allows resume succeeds and posts frame.
      allowResume = true;
      h.controller.claimPlayback();
      await vi.advanceTimersByTimeAsync(1);
      await Promise.resolve();
      expect(engine.isOutputRunning()).toBe(true);

      sendPlaybackStart(sock, {
        playbackId: 'pb_browser_ok',
        generation: 2,
        kind: 'proactive_digest',
      });
      sendPlaybackFrame(sock, { generation: 2, seq: 0 });
      await vi.advanceTimersByTimeAsync(0);
      expect(postedFrames.length).toBeGreaterThanOrEqual(1);
    } finally {
      h.controller.destroyForTests();
    }
  });

  it('REPRO-4: records exact DiagPlaybackKind (never none) and browser_playback_failed for catchup_recap and proactive kinds', async () => {
    const kinds = [
      'catchup_recap',
      'proactive_digest',
      'proactive_update',
      'proactive_catchup_recap',
    ] as const;

    for (const kind of kinds) {
      const audio = new ControllableOutputAudioEngine();
      audio.outputRunning = false;
      const h = createHarness(audio);
      try {
        const sock = await connectReady(h, { claimPlayback: false });
        sendPlaybackStart(sock, { playbackId: `pb_${kind}`, generation: 1, kind });
        sendPlaybackFrame(sock, { generation: 1, seq: 0 });
        await vi.advanceTimersByTimeAsync(0);

        const attempt = h.controller.diagnosticsSnapshot.currentAttempt;
        expect(attempt).not.toBeNull();
        const started = attempt!.stages.find((s) => s.stage === 'reply.playback_started');
        const firstFrame = attempt!.stages.find((s) => s.stage === 'reply.first_frame_received');
        const ended = attempt!.stages.find((s) => s.stage === 'reply.playback_ended');
        expect(started?.playback_kind).toBe(kind);
        expect(firstFrame?.playback_kind).toBe(kind);
        expect(ended?.playback_kind).toBe(kind);
        expect(ended?.outcome).toBe('failed');
        expect(attempt!.speech_failed_reason).toBe('browser_playback_failed');
      } finally {
        h.controller.destroyForTests();
      }
    }
  });

  it('distinguishes explicit Stop from watchdog/error interruptions (preserving #8250 compatibility)', async () => {
    const audio = new ControllableOutputAudioEngine();
    const h = createHarness(audio);
    try {
      const sock = await connectReady(h, { claimPlayback: true });

      // 1. Explicit Stop via stopPlayback('user_stop') sends reason='user_stop'.
      sendPlaybackStart(sock, { playbackId: 'pb_explicit', generation: 1, kind: 'reply' });
      h.controller.stopPlayback('user_stop');
      expect(sock.controls('session.cancel')[0]).toMatchObject({
        playback_id: 'pb_explicit',
        generation: 1,
        reason: 'user_stop',
      });

      // 2. Watchdog stall sends reason='playback_send_stalled' + playback.ack(interrupted).
      sock.sent.length = 0;
      sendPlaybackStart(sock, {
        playbackId: 'pb_watchdog',
        generation: 2,
        kind: 'catchup_recap',
      });
      await vi.advanceTimersByTimeAsync(10_000);
      expect(sock.controls('playback.ack')).toEqual([
        expect.objectContaining({
          playback_id: 'pb_watchdog',
          generation: 2,
          status: 'interrupted',
        }),
      ]);
      expect(sock.controls('session.cancel')).toEqual([
        expect.objectContaining({
          playback_id: 'pb_watchdog',
          generation: 2,
          reason: 'playback_send_stalled',
        }),
      ]);

      // 3. Output-suspended enqueue error sends reason='playback_error' + playback.ack(interrupted).
      sock.sent.length = 0;
      audio.outputRunning = false;
      sendPlaybackStart(sock, { playbackId: 'pb_err', generation: 3, kind: 'catchup_recap' });
      sendPlaybackFrame(sock, { generation: 3, seq: 0 });
      await vi.advanceTimersByTimeAsync(0);
      expect(sock.controls('playback.ack')).toEqual([
        expect.objectContaining({
          playback_id: 'pb_err',
          generation: 3,
          status: 'interrupted',
        }),
      ]);
      expect(sock.controls('session.cancel')).toEqual([
        expect.objectContaining({
          playback_id: 'pb_err',
          generation: 3,
          reason: 'playback_error',
        }),
      ]);
    } finally {
      h.controller.destroyForTests();
    }
  });

  it('preserves intentional background audio policy when output is genuinely running in manual mode', async () => {
    const audio = new ControllableOutputAudioEngine();
    audio.outputRunning = true;
    const h = createHarness(audio);
    try {
      const sock = await connectReady(h, { claimPlayback: true });

      // Active playback continues when tab goes hidden in manual mode (not hands-free).
      sendPlaybackStart(sock, { playbackId: 'pb_bg_cue', generation: 1, kind: 'cue' });
      setVisibility('hidden');
      expect(h.controller.getState().playbackActive).toBe(true);
      expect(sock.controls('session.cancel')).toHaveLength(0);

      sendPlaybackFrame(sock, { generation: 1, seq: 0, isCue: true });
      sendPlaybackEnd(sock, {
        playbackId: 'pb_bg_cue',
        generation: 1,
        reason: 'generated',
        lastSentSeq: 0,
      });
      await vi.advanceTimersByTimeAsync(0);
      expect(audio.enqueued).toEqual([{ generation: 1, seq: 0 }]);

      audio.renderedCallback?.(1, 0, 0, { consumed: true, nonzero: true, isCue: true });
      expect(h.controller.getState().playbackActive).toBe(false);
      expect(sock.controls('session.cancel')).toHaveLength(0);
      expect(
        sock
          .controls('playback.ack')
          .some((a) => a.playback_id === 'pb_bg_cue' && a.status === 'completed')
      ).toBe(true);

      // Eligible reply playback also completes cleanly while backgrounded when output is running.
      sendPlaybackStart(sock, { playbackId: 'pb_bg_reply', generation: 2, kind: 'reply' });
      sendPlaybackFrame(sock, { generation: 2, seq: 0 });
      sendPlaybackEnd(sock, {
        playbackId: 'pb_bg_reply',
        generation: 2,
        reason: 'generated',
        lastSentSeq: 0,
      });
      await vi.advanceTimersByTimeAsync(0);
      audio.renderedCallback?.(2, 0, 0, { consumed: true, nonzero: true, isCue: false });
      expect(h.controller.getState().playbackActive).toBe(false);
      expect(sock.controls('session.cancel')).toHaveLength(0);
      expect(
        sock
          .controls('playback.ack')
          .some((a) => a.playback_id === 'pb_bg_reply' && a.status === 'completed')
      ).toBe(true);
    } finally {
      h.controller.destroyForTests();
    }
  });
});
