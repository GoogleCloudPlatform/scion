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
import { VoiceController } from './voice-controller.js';
import {
  defaultAudioFormat,
  encodeAudioFrame,
  FrameFlags,
  FrameKind,
  VOICE_PROTOCOL_VERSION,
} from './voice-protocol.js';
import { CountingAudioEngine, RecordingSocket } from './testing/voice-fakes.js';

interface Harness {
  controller: VoiceController;
  audio: CountingAudioEngine;
  sockets: RecordingSocket[];
  socket: () => RecordingSocket;
}

function createHarness(): Harness {
  const audio = new CountingAudioEngine();
  const sockets: RecordingSocket[] = [];
  const controller = new VoiceController({
    audioEngine: audio,
    wsOptions: {
      url: 'ws://localhost:8080/api/v1/voice/ws',
      wsFactory: () => {
        const s = new RecordingSocket();
        sockets.push(s);
        return s as unknown as WebSocket;
      },
    },
  });
  return {
    controller,
    audio,
    sockets,
    socket: () => sockets[sockets.length - 1],
  };
}

async function connectWithFormat(
  h: Harness,
  opts: {
    sessionId?: string;
    epoch?: number;
    frameDurationMs?: number;
    creditWindow?: number;
  } = {}
): Promise<RecordingSocket> {
  const p = h.controller.connect();
  const sock = h.socket();
  sock.readyState = RecordingSocket.OPEN;
  sock.onopen?.(new Event('open'));
  sock.receive(
    JSON.stringify({
      v: VOICE_PROTOCOL_VERSION,
      type: 'session.ready',
      capabilities: ['spoken_confirm_v1', 'play_retry_v1'],
      session_id: opts.sessionId ?? 'vs_wd_1',
      epoch: opts.epoch ?? 1,
      audio: {
        ...defaultAudioFormat(),
        frame_duration_ms: opts.frameDurationMs ?? 20,
      },
      credit_window_frames: opts.creditWindow ?? 64,
      idle_timeout_ms: 60_000,
      pending_count: 0,
      reconciled: true,
    })
  );
  await p;
  return sock;
}

function sendPlaybackStart(
  sock: RecordingSocket,
  opts: {
    epoch?: number;
    playbackId: string;
    generation: number;
    kind?: string;
    startSeq?: number;
    frameDurationMs?: number;
    messageIds?: string[];
    attemptId?: string;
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
      kind: opts.kind ?? 'receipt',
      audio: {
        ...defaultAudioFormat(),
        frame_duration_ms: opts.frameDurationMs ?? 20,
      },
      start_seq: opts.startSeq ?? 0,
      ...(opts.messageIds ? { message_ids: opts.messageIds } : {}),
      ...(opts.attemptId ? { attempt_id: opts.attemptId } : {}),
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
    payload: new Uint8Array(64),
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

describe('VoiceController client playback watchdog & idempotency guards', () => {
  let harness: Harness;

  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-12-29T00:00:00.000Z'));
    harness = createHarness();
  });

  afterEach(() => {
    harness.controller.destroyForTests();
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('Phase 2 post-generated drain stall fires at exact D_outstanding + 5s for 3f@20ms, 64f@20ms, and 64f@60ms', async () => {
    // 3 frames @ 20ms => D_outstanding = 60ms => fires at 5060ms
    const sock = await connectWithFormat(harness, { frameDurationMs: 20, creditWindow: 64 });
    sendPlaybackStart(sock, { playbackId: 'pb_3f', generation: 1, kind: 'receipt' });
    for (let i = 0; i < 3; i++) {
      sendPlaybackFrame(sock, { generation: 1, seq: i });
    }
    sendPlaybackEnd(sock, { playbackId: 'pb_3f', generation: 1, lastSentSeq: 2 });

    await vi.advanceTimersByTimeAsync(5_059);
    expect(harness.controller.getState().playbackActive).toBe(true);
    expect(sock.controls('session.cancel')).toHaveLength(0);

    await vi.advanceTimersByTimeAsync(1);
    expect(harness.controller.getState().playbackActive).toBe(false);
    expect(harness.audio.flushedMinGenerations).toContain(2);
    expect(sock.controls('playback.ack')).toEqual([
      expect.objectContaining({
        playback_id: 'pb_3f',
        generation: 1,
        status: 'interrupted',
      }),
    ]);
    expect(sock.controls('session.cancel')).toEqual([
      expect.objectContaining({
        playback_id: 'pb_3f',
        generation: 1,
        reason: 'playback_stalled',
      }),
    ]);

    // 64 frames @ 20ms => D_outstanding = 1280ms => fires at 6280ms
    sendPlaybackStart(sock, { playbackId: 'pb_64f_20', generation: 2, kind: 'receipt' });
    for (let i = 0; i < 64; i++) {
      sendPlaybackFrame(sock, { generation: 2, seq: i });
    }
    sendPlaybackEnd(sock, { playbackId: 'pb_64f_20', generation: 2, lastSentSeq: 63 });

    await vi.advanceTimersByTimeAsync(6_279);
    expect(harness.controller.getState().playbackActive).toBe(true);
    await vi.advanceTimersByTimeAsync(1);
    expect(harness.controller.getState().playbackActive).toBe(false);
    expect(sock.controls('session.cancel')).toHaveLength(2);
    expect(sock.controls('session.cancel')[1]).toMatchObject({
      playback_id: 'pb_64f_20',
      generation: 2,
      reason: 'playback_stalled',
    });

    // 64 frames @ 60ms => D_outstanding = 3840ms => fires at 8840ms
    harness.controller.destroyForTests();
    harness = createHarness();
    const sock60 = await connectWithFormat(harness, { frameDurationMs: 60, creditWindow: 64 });
    sendPlaybackStart(sock60, {
      playbackId: 'pb_64f_60',
      generation: 1,
      kind: 'receipt',
      frameDurationMs: 60,
    });
    for (let i = 0; i < 64; i++) {
      sendPlaybackFrame(sock60, { generation: 1, seq: i });
    }
    sendPlaybackEnd(sock60, { playbackId: 'pb_64f_60', generation: 1, lastSentSeq: 63 });

    await vi.advanceTimersByTimeAsync(8_839);
    expect(harness.controller.getState().playbackActive).toBe(true);
    await vi.advanceTimersByTimeAsync(1);
    expect(harness.controller.getState().playbackActive).toBe(false);
    expect(sock60.controls('session.cancel')).toEqual([
      expect.objectContaining({
        playback_id: 'pb_64f_60',
        generation: 1,
        reason: 'playback_stalled',
      }),
    ]);
    // Never emits a completed ack on stall.
    expect(sock60.controls('playback.ack').filter((a) => a.status === 'completed')).toHaveLength(0);
  });

  it('Phase 1a pre-generated local buffer stall fires at D_outstanding + 5s and incoming frames do not starve anchor', async () => {
    const sock = await connectWithFormat(harness, { frameDurationMs: 20, creditWindow: 64 });
    sendPlaybackStart(sock, { playbackId: 'pb_local', generation: 1, kind: 'receipt' });
    for (let i = 0; i < 10; i++) {
      sendPlaybackFrame(sock, { generation: 1, seq: i });
    }
    // 10 frames @ 20ms = 200ms + 5000ms = 5200ms.
    await vi.advanceTimersByTimeAsync(3_000);
    // 5 more frames arrive while AudioContext is still wedged (lastAckedSeq=-1).
    // Buffer was already non-empty, so anchor stays at t=0; D_outstanding = 15 * 20 = 300ms -> deadline 5300ms.
    for (let i = 10; i < 15; i++) {
      sendPlaybackFrame(sock, { generation: 1, seq: i });
    }

    await vi.advanceTimersByTimeAsync(2_299);
    expect(harness.controller.getState().playbackActive).toBe(true);
    await vi.advanceTimersByTimeAsync(1);
    expect(harness.controller.getState().playbackActive).toBe(false);
    expect(sock.controls('session.cancel')).toEqual([
      expect.objectContaining({
        playback_id: 'pb_local',
        generation: 1,
        reason: 'playback_send_stalled',
      }),
    ]);
  });

  it('Phase 1b pre-generated network stall fires at 10s when no unrendered frames are buffered', async () => {
    const sock = await connectWithFormat(harness, { frameDurationMs: 20, creditWindow: 64 });
    sendPlaybackStart(sock, { playbackId: 'pb_net', generation: 1, kind: 'receipt' });

    await vi.advanceTimersByTimeAsync(9_999);
    expect(harness.controller.getState().playbackActive).toBe(true);
    expect(sock.controls('session.cancel')).toHaveLength(0);

    await vi.advanceTimersByTimeAsync(1);
    expect(harness.controller.getState().playbackActive).toBe(false);
    expect(sock.controls('session.cancel')).toEqual([
      expect.objectContaining({
        playback_id: 'pb_net',
        generation: 1,
        reason: 'playback_send_stalled',
      }),
    ]);
  });

  it('never interrupts a healthy slow drain, and duplicate rendered callbacks do not starve watchdog', async () => {
    const sock = await connectWithFormat(harness, { frameDurationMs: 20, creditWindow: 64 });
    sendPlaybackStart(sock, { playbackId: 'pb_slow', generation: 1, kind: 'receipt' });
    for (let i = 0; i < 12; i++) {
      sendPlaybackFrame(sock, { generation: 1, seq: i });
    }
    sendPlaybackEnd(sock, { playbackId: 'pb_slow', generation: 1, lastSentSeq: 11 });

    // Drain 1 frame every 1500ms across 18s — always real forward progress.
    for (let i = 0; i < 12; i++) {
      await vi.advanceTimersByTimeAsync(1_500);
      expect(harness.controller.getState().playbackActive).toBe(true);
      harness.audio.renderedCallback?.(1, i, 11 - i);
    }
    expect(harness.controller.getState().playbackActive).toBe(false);
    expect(sock.controls('session.cancel')).toHaveLength(0);
    expect(sock.controls('playback.ack').some((a) => a.status === 'completed')).toBe(true);

    // Anti-starvation: duplicate rendered callbacks (seq <= lastAckedSeq) must not extend deadline.
    sendPlaybackStart(sock, { playbackId: 'pb_dup', generation: 2, kind: 'receipt' });
    for (let i = 0; i < 5; i++) {
      sendPlaybackFrame(sock, { generation: 2, seq: i });
    }
    sendPlaybackEnd(sock, { playbackId: 'pb_dup', generation: 2, lastSentSeq: 4 });
    // Render frame 0 at t=0 -> remaining = 4 frames (80ms) -> deadline = 5080ms.
    harness.audio.renderedCallback?.(2, 0, 4);
    await vi.advanceTimersByTimeAsync(3_000);
    // Duplicate seq=0 arrives at t=3000ms: must NOT push deadline past 5080ms.
    harness.audio.renderedCallback?.(2, 0, 4);
    await vi.advanceTimersByTimeAsync(2_079);
    expect(harness.controller.getState().playbackActive).toBe(true);
    await vi.advanceTimersByTimeAsync(1);
    expect(harness.controller.getState().playbackActive).toBe(false);
    expect(sock.controls('session.cancel')).toEqual([
      expect.objectContaining({
        playback_id: 'pb_dup',
        generation: 2,
        reason: 'playback_stalled',
      }),
    ]);
  });

  it('covers stalled cue playback with bounded watchdog while letting healthy cue playback complete cleanly', async () => {
    const sock = await connectWithFormat(harness, { frameDurationMs: 20, creditWindow: 64 });

    // Healthy cue playback renders and completes with zero cancellations.
    sendPlaybackStart(sock, { playbackId: 'pb_cue_ok', generation: 1, kind: 'cue' });
    sendPlaybackFrame(sock, { generation: 1, seq: 0, isCue: true });
    sendPlaybackEnd(sock, { playbackId: 'pb_cue_ok', generation: 1, lastSentSeq: 0 });
    harness.audio.renderedCallback?.(1, 0, 0);
    expect(harness.controller.getState().playbackActive).toBe(false);
    expect(sock.controls('session.cancel')).toHaveLength(0);
    expect(
      sock
        .controls('playback.ack')
        .some((a) => a.playback_id === 'pb_cue_ok' && a.status === 'completed')
    ).toBe(true);

    // Stalled post-generated cue (0 rendered frames) settles at exact D_outstanding + 5s (5020ms).
    sendPlaybackStart(sock, { playbackId: 'pb_cue_stall', generation: 2, kind: 'cue' });
    sendPlaybackFrame(sock, { generation: 2, seq: 0, isCue: true });
    sendPlaybackEnd(sock, { playbackId: 'pb_cue_stall', generation: 2, lastSentSeq: 0 });

    await vi.advanceTimersByTimeAsync(5_019);
    expect(harness.controller.getState().playbackActive).toBe(true);
    expect(sock.controls('session.cancel')).toHaveLength(0);

    await vi.advanceTimersByTimeAsync(1);
    expect(harness.controller.getState().playbackActive).toBe(false);
    expect(harness.audio.flushedMinGenerations).toContain(3);
    expect(sock.controls('session.cancel')).toEqual([
      expect.objectContaining({
        playback_id: 'pb_cue_stall',
        generation: 2,
        reason: 'playback_stalled',
      }),
    ]);
    expect(
      sock
        .controls('playback.ack')
        .filter((a) => a.playback_id === 'pb_cue_stall' && a.status === 'interrupted')
    ).toHaveLength(1);
    expect(
      sock
        .controls('playback.ack')
        .filter((a) => a.playback_id === 'pb_cue_stall' && a.status === 'completed')
    ).toHaveLength(0);

    // Stalled cue with 0 frames arriving settles at Phase 1b (10s).
    sendPlaybackStart(sock, { playbackId: 'pb_cue_zero', generation: 3, kind: 'cue' });
    await vi.advanceTimersByTimeAsync(9_999);
    expect(harness.controller.getState().playbackActive).toBe(true);
    await vi.advanceTimersByTimeAsync(1);
    expect(harness.controller.getState().playbackActive).toBe(false);
    expect(sock.controls('session.cancel')).toHaveLength(2);
    expect(sock.controls('session.cancel')[1]).toMatchObject({
      playback_id: 'pb_cue_zero',
      generation: 3,
      reason: 'playback_send_stalled',
    });
  });

  it('fences stale watchdog across reconnect/resume with reused playback_id and new epoch/generation', async () => {
    const sock1 = await connectWithFormat(harness, {
      sessionId: 'vs_reuse',
      epoch: 1,
      frameDurationMs: 20,
      creditWindow: 64,
    });
    sendPlaybackStart(sock1, {
      epoch: 1,
      playbackId: 'pb_reused',
      generation: 1,
      kind: 'receipt',
    });
    sendPlaybackFrame(sock1, { epoch: 1, generation: 1, seq: 0 });
    sendPlaybackEnd(sock1, {
      epoch: 1,
      playbackId: 'pb_reused',
      generation: 1,
      lastSentSeq: 0,
    });

    // Advance 4s (before 5020ms deadline), then drop and reconnect with epoch=2 reusing playback_id.
    await vi.advanceTimersByTimeAsync(4_000);
    sock1.drop(1006, 'network_drop');

    const sock2 = await connectWithFormat(harness, {
      sessionId: 'vs_reuse',
      epoch: 2,
      frameDurationMs: 20,
      creditWindow: 64,
    });
    sendPlaybackStart(sock2, {
      epoch: 2,
      playbackId: 'pb_reused',
      generation: 2,
      kind: 'receipt',
    });
    sendPlaybackFrame(sock2, { epoch: 2, generation: 2, seq: 0 });
    sendPlaybackEnd(sock2, {
      epoch: 2,
      playbackId: 'pb_reused',
      generation: 2,
      lastSentSeq: 0,
    });

    // Advance past old deadline (1500ms more -> 5500ms from epoch 1 start, only 1500ms into epoch 2).
    await vi.advanceTimersByTimeAsync(1_500);
    expect(harness.controller.getState().playbackActive).toBe(true);
    expect(sock1.controls('session.cancel')).toHaveLength(0);
    expect(sock2.controls('session.cancel')).toHaveLength(0);

    // Complete epoch 2 cleanly before its own 5020ms deadline.
    harness.audio.renderedCallback?.(2, 0, 0);
    expect(harness.controller.getState().playbackActive).toBe(false);
    expect(sock2.controls('playback.ack').some((a) => a.status === 'completed')).toBe(true);
    expect(sock2.controls('session.cancel')).toHaveLength(0);
  });

  it('interruptPlayback and racing handlePlaybackEnd are strictly idempotent per attempt', async () => {
    const sock = await connectWithFormat(harness, { frameDurationMs: 20, creditWindow: 64 });
    // Seed a reply card and start reply playback.
    sock.receive(
      JSON.stringify({
        v: VOICE_PROTOCOL_VERSION,
        type: 'reply.card',
        epoch: 1,
        message_id: 'msg_r1',
        agent_name: 'agent-a',
        summary: 'Reply summary',
        playback_state: 'playing',
      })
    );
    sendPlaybackStart(sock, {
      playbackId: 'pb_reply_1',
      generation: 1,
      kind: 'reply',
      messageIds: ['msg_r1'],
      attemptId: 'pa-1',
    });
    sendPlaybackFrame(sock, { generation: 1, seq: 0 });
    sendPlaybackEnd(sock, { playbackId: 'pb_reply_1', generation: 1, lastSentSeq: 0 });

    // Watchdog fires at 5020ms -> emits exactly 1 interrupted ack and 1 session.cancel.
    await vi.advanceTimersByTimeAsync(5_020);
    expect(harness.controller.getState().playbackActive).toBe(false);
    expect(sock.controls('playback.ack')).toHaveLength(1);
    expect(sock.controls('session.cancel')).toHaveLength(1);

    // Second interrupt attempt (e.g. user Stop right after watchdog) is a no-op.
    harness.controller.stopPlayback('user_stop');
    (
      harness.controller as unknown as { interruptPlayback: (reason: string) => void }
    ).interruptPlayback('user_stop');
    expect(sock.controls('playback.ack')).toHaveLength(1);
    expect(sock.controls('session.cancel')).toHaveLength(1);

    // Racing playback.end(cancelled) and playback.end(generated) for the same attempt are no-ops.
    const diagBefore = harness.controller.diagnosticsSnapshot;
    const flushCountBefore = harness.audio.flushedMinGenerations.length;
    sendPlaybackEnd(sock, {
      playbackId: 'pb_reply_1',
      generation: 1,
      reason: 'cancelled',
      lastSentSeq: 0,
    });
    sendPlaybackEnd(sock, {
      playbackId: 'pb_reply_1',
      generation: 1,
      reason: 'generated',
      lastSentSeq: 0,
    });
    // Also invoke handlePlaybackEnd directly (bypassing wsClient generation fence) to pin controller guard.
    (
      harness.controller as unknown as {
        handlePlaybackEnd: (msg: {
          v: number;
          type: 'playback.end';
          epoch: number;
          playback_id: string;
          generation: number;
          reason: 'cancelled' | 'generated';
          last_sent_seq: number;
        }) => void;
      }
    ).handlePlaybackEnd({
      v: VOICE_PROTOCOL_VERSION,
      type: 'playback.end',
      epoch: 1,
      playback_id: 'pb_reply_1',
      generation: 1,
      reason: 'cancelled',
      last_sent_seq: 0,
    });
    const diagAfter = harness.controller.diagnosticsSnapshot;
    expect(diagAfter).toEqual(diagBefore);
    expect(harness.audio.flushedMinGenerations).toHaveLength(flushCountBefore);
    expect(sock.controls('playback.ack').filter((a) => a.status === 'completed')).toHaveLength(0);
    // Card is NOT marked completed.
    expect(
      harness.controller.getState().replyCards.find((c) => c.message_id === 'msg_r1')
        ?.playback_state
    ).not.toBe('completed');
  });

  it('fences direct timeout callback on sessionId/epoch mismatch and clears watchdog timer on exit paths', async () => {
    const sock = await connectWithFormat(harness, {
      sessionId: 'vs_scope_1',
      epoch: 1,
      frameDurationMs: 20,
      creditWindow: 64,
    });
    sendPlaybackStart(sock, {
      epoch: 1,
      playbackId: 'pb_scope',
      generation: 1,
      kind: 'receipt',
    });
    sendPlaybackFrame(sock, { epoch: 1, generation: 1, seq: 0 });

    const internal = harness.controller as unknown as {
      playbackAttemptToken: number;
      playbackWatchdogTimer: ReturnType<typeof setTimeout> | null;
      handlePlaybackWatchdogTimeout: (scope: {
        sessionId: string | null;
        epoch: number;
        playbackId: string;
        generation: number;
        attemptToken: number;
        attemptId: string | null;
      }) => void;
      resetPlaybackTracking: () => void;
    };
    expect(internal.playbackWatchdogTimer).not.toBeNull();
    const token = internal.playbackAttemptToken;

    // Mismatched sessionId with otherwise identical scope is fenced.
    internal.handlePlaybackWatchdogTimeout({
      sessionId: 'vs_other',
      epoch: 1,
      playbackId: 'pb_scope',
      generation: 1,
      attemptToken: token,
      attemptId: null,
    });
    expect(harness.controller.getState().playbackActive).toBe(true);

    // Mismatched epoch with otherwise identical scope is fenced.
    internal.handlePlaybackWatchdogTimeout({
      sessionId: 'vs_scope_1',
      epoch: 2,
      playbackId: 'pb_scope',
      generation: 1,
      attemptToken: token,
      attemptId: null,
    });
    expect(harness.controller.getState().playbackActive).toBe(true);
    expect(sock.controls('session.cancel')).toHaveLength(0);

    // Exit paths clear the pending watchdog timer immediately (delta returns to baseline).
    const baseBeforeMicOff = vi.getTimerCount();
    sendPlaybackStart(sock, {
      epoch: 1,
      playbackId: 'pb_micoff_clear',
      generation: 2,
      kind: 'receipt',
    });
    expect(internal.playbackWatchdogTimer).not.toBeNull();
    expect(vi.getTimerCount()).toBe(baseBeforeMicOff + 1);
    harness.controller.micOff();
    expect(internal.playbackWatchdogTimer).toBeNull();
    expect(vi.getTimerCount()).toBe(baseBeforeMicOff);

    const baseBeforeReset = vi.getTimerCount();
    sendPlaybackStart(sock, {
      epoch: 1,
      playbackId: 'pb_reset_clear',
      generation: 3,
      kind: 'receipt',
    });
    expect(internal.playbackWatchdogTimer).not.toBeNull();
    expect(vi.getTimerCount()).toBe(baseBeforeReset + 1);
    internal.resetPlaybackTracking();
    expect(internal.playbackWatchdogTimer).toBeNull();
    expect(vi.getTimerCount()).toBe(baseBeforeReset);

    const baseBeforeDrop = vi.getTimerCount();
    sendPlaybackStart(sock, {
      epoch: 1,
      playbackId: 'pb_drop_clear',
      generation: 4,
      kind: 'receipt',
    });
    expect(internal.playbackWatchdogTimer).not.toBeNull();
    expect(vi.getTimerCount()).toBe(baseBeforeDrop + 1);
    sock.drop(1006, 'network_drop');
    expect(internal.playbackWatchdogTimer).toBeNull();

    const sock2 = await connectWithFormat(harness, {
      sessionId: 'vs_scope_2',
      epoch: 2,
      frameDurationMs: 20,
      creditWindow: 64,
    });
    const baseBeforeTeardown = vi.getTimerCount();
    sendPlaybackStart(sock2, {
      epoch: 2,
      playbackId: 'pb_teardown_clear',
      generation: 1,
      kind: 'receipt',
    });
    expect(internal.playbackWatchdogTimer).not.toBeNull();
    expect(vi.getTimerCount()).toBe(baseBeforeTeardown + 1);
    harness.controller.teardown('account_teardown');
    expect(internal.playbackWatchdogTimer).toBeNull();
    expect(vi.getTimerCount()).toBeLessThanOrEqual(baseBeforeTeardown);
  });

  it('anchors Phase 2 deadline to the first generated end and ignores duplicate generated ends while preserving later interruption and render progress', async () => {
    const sock = await connectWithFormat(harness, { frameDurationMs: 20, creditWindow: 64 });
    sendPlaybackStart(sock, { playbackId: 'pb_dup_end', generation: 1, kind: 'receipt' });
    sendPlaybackFrame(sock, { generation: 1, seq: 0 });
    sendPlaybackEnd(sock, { playbackId: 'pb_dup_end', generation: 1, lastSentSeq: 0 });

    // Duplicate generated end at 4000ms (even with a larger lastSentSeq) must NOT extend the 5020ms deadline.
    await vi.advanceTimersByTimeAsync(4_000);
    sendPlaybackEnd(sock, { playbackId: 'pb_dup_end', generation: 1, lastSentSeq: 9 });
    await vi.advanceTimersByTimeAsync(1_019);
    expect(harness.controller.getState().playbackActive).toBe(true);
    expect(sock.controls('session.cancel')).toHaveLength(0);

    await vi.advanceTimersByTimeAsync(1);
    expect(harness.controller.getState().playbackActive).toBe(false);
    expect(sock.controls('session.cancel')).toHaveLength(1);
    expect(sock.controls('session.cancel')[0]).toMatchObject({
      playback_id: 'pb_dup_end',
      generation: 1,
      reason: 'playback_stalled',
    });

    // Valid later interruption after generated end still settles the active playback.
    sendPlaybackStart(sock, { playbackId: 'pb_late_cancel', generation: 2, kind: 'receipt' });
    sendPlaybackFrame(sock, { generation: 2, seq: 0 });
    sendPlaybackEnd(sock, { playbackId: 'pb_late_cancel', generation: 2, lastSentSeq: 0 });
    await vi.advanceTimersByTimeAsync(1_000);
    sendPlaybackEnd(sock, {
      playbackId: 'pb_late_cancel',
      generation: 2,
      reason: 'cancelled',
      lastSentSeq: 0,
    });
    expect(harness.controller.getState().playbackActive).toBe(false);
    // Watchdog cleared; advancing past original deadline emits no extra cancel.
    await vi.advanceTimersByTimeAsync(10_000);
    expect(sock.controls('session.cancel')).toHaveLength(1);

    // Real render progress after a duplicate generated end still completes cleanly using the original lastSentSeq.
    sendPlaybackStart(sock, { playbackId: 'pb_dup_render', generation: 3, kind: 'receipt' });
    sendPlaybackFrame(sock, { generation: 3, seq: 0 });
    sendPlaybackEnd(sock, { playbackId: 'pb_dup_render', generation: 3, lastSentSeq: 0 });
    await vi.advanceTimersByTimeAsync(1_000);
    sendPlaybackEnd(sock, { playbackId: 'pb_dup_render', generation: 3, lastSentSeq: 5 });
    harness.audio.renderedCallback?.(3, 0, 0);
    expect(harness.controller.getState().playbackActive).toBe(false);
    expect(
      sock
        .controls('playback.ack')
        .some((a) => a.playback_id === 'pb_dup_render' && a.status === 'completed')
    ).toBe(true);
  });

  it('ignores unrelated playback.end for mismatched playback_id, generation, or epoch without cancelling, crediting, or altering timers', async () => {
    const sock = await connectWithFormat(harness, {
      epoch: 1,
      frameDurationMs: 20,
      creditWindow: 64,
    });
    sendPlaybackStart(sock, {
      epoch: 1,
      playbackId: 'pb_current',
      generation: 1,
      kind: 'receipt',
    });
    sendPlaybackFrame(sock, { epoch: 1, generation: 1, seq: 0 });

    // Mismatched playback_id (interrupted and generated) must be ignored.
    sendPlaybackEnd(sock, {
      epoch: 1,
      playbackId: 'pb_other',
      generation: 1,
      reason: 'interrupted',
      lastSentSeq: 0,
    });
    sendPlaybackEnd(sock, {
      epoch: 1,
      playbackId: 'pb_other',
      generation: 1,
      reason: 'generated',
      lastSentSeq: 0,
    });
    // Mismatched generation (future gen=2) and mismatched epoch (epoch=2) must be ignored.
    sendPlaybackEnd(sock, {
      epoch: 1,
      playbackId: 'pb_current',
      generation: 2,
      reason: 'cancelled',
      lastSentSeq: 0,
    });
    sendPlaybackEnd(sock, {
      epoch: 2,
      playbackId: 'pb_current',
      generation: 1,
      reason: 'cancelled',
      lastSentSeq: 0,
    });

    expect(harness.controller.getState().playbackActive).toBe(true);
    expect(sock.controls('playback.ack')).toHaveLength(0);
    expect(sock.controls('session.cancel')).toHaveLength(0);

    // Original Phase 1a timer (5020ms) is unaltered and still fires on schedule if stalled,
    // or a genuine matching terminal end still settles the active playback cleanly.
    await vi.advanceTimersByTimeAsync(2_000);
    expect(harness.controller.getState().playbackActive).toBe(true);
    sendPlaybackEnd(sock, {
      epoch: 1,
      playbackId: 'pb_current',
      generation: 1,
      reason: 'cancelled',
      lastSentSeq: 0,
    });
    expect(harness.controller.getState().playbackActive).toBe(false);
  });

  it('gives a first late frame arriving near the end of Phase 1b its own Phase 1a drain window', async () => {
    const sock = await connectWithFormat(harness, { frameDurationMs: 20, creditWindow: 64 });
    sendPlaybackStart(sock, { playbackId: 'pb_late_first', generation: 1, kind: 'receipt' });
    await vi.advanceTimersByTimeAsync(9_900);
    sendPlaybackFrame(sock, { generation: 1, seq: 0 });
    await vi.advanceTimersByTimeAsync(5_019);
    expect(harness.controller.getState().playbackActive).toBe(true);
    await vi.advanceTimersByTimeAsync(1);
    expect(harness.controller.getState().playbackActive).toBe(false);
    expect(sock.controls('session.cancel')).toEqual([
      expect.objectContaining({
        playback_id: 'pb_late_first',
        generation: 1,
        reason: 'playback_send_stalled',
      }),
    ]);
  });
});
