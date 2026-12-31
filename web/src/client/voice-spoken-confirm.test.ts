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
 * Web side of live spoken sending (ptone/scion#12763, slice 1b). Everything
 * here runs against a scripted mock Hub with synthetic audio: it shows what
 * the browser sends and shows. Hub-side fence, readback and dispatch counts
 * are covered by the Go suites and are NOT claimed here.
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  createAutoHarness,
  type AutoHarness,
  type RecordingSocket,
} from './testing/voice-fakes.js';
import { silence, tone } from './testing/synthetic-pcm.js';
import { resetVoiceEventsStateForTests } from './voice-events.js';
import { SPOKEN_SEND_UNAVAILABLE_COPY, SPOKEN_UNSUPPORTED_COPY } from './voice-controller.js';
import {
  decodeAudioFrame,
  defaultAudioFormat,
  encodeAudioFrame,
  FrameKind,
} from './voice-protocol.js';

const speech = (ms: number) => tone(-20, ms);

/** Types of control frames that would be a send-capable bypass in this protocol. */
const OBSOLETE_SEND_FRAMES = ['draft.action'];

function obsoleteSendFrames(sock: RecordingSocket): Array<Record<string, unknown>> {
  return sock
    .controls()
    .filter(
      (c) =>
        OBSOLETE_SEND_FRAMES.includes(String(c.type)) ||
        (c.type === 'card.action' && c.action === 'ask_update')
    );
}

function playback(
  sock: RecordingSocket,
  id: string,
  generation: number,
  frames: number,
  kind: 'receipt' | 'reply' = 'receipt'
): void {
  sock.receive(
    JSON.stringify({
      v: 1,
      type: 'playback.start',
      epoch: 1,
      playback_id: id,
      stream_id: 1,
      generation,
      kind,
      audio: defaultAudioFormat(),
      total_frames: frames,
      start_seq: 0,
    })
  );
  for (let seq = 0; seq < frames; seq++) {
    sock.receive(
      encodeAudioFrame({
        version: 1,
        kind: FrameKind.Playback,
        flags: 0,
        streamId: 1,
        epoch: 1,
        generation,
        sequence: seq,
        payload: new Uint8Array(960),
      }) as unknown as string
    );
  }
  sock.receive(
    JSON.stringify({
      v: 1,
      type: 'playback.end',
      epoch: 1,
      playback_id: id,
      generation,
      reason: 'generated',
      last_sent_seq: frames - 1,
    })
  );
}

function inputFrames(sock: RecordingSocket): Array<{ streamId: number; sequence: number }> {
  return sock.sent
    .filter((r) => r.binary)
    .map((r) => decodeAudioFrame(r.binary!))
    .map((f) => ({ streamId: f.streamId, sequence: f.sequence }));
}

function acks(sock: RecordingSocket): Array<{ status: string; seq: number; playback_id: string }> {
  return sock.controls('playback.ack').map((a) => ({
    status: String(a.status),
    seq: Number(a.seq),
    playback_id: String(a.playback_id),
  }));
}

describe('spoken_confirm_v1 on the web', () => {
  let h: AutoHarness;
  const open: AutoHarness[] = [];

  function harness(options?: Parameters<typeof createAutoHarness>[0]): AutoHarness {
    h = createAutoHarness(options);
    open.push(h);
    return h;
  }

  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(1_800_000_000_000);
  });

  afterEach(() => {
    while (open.length > 0) open.pop()!.controller.destroyForTests();
    resetVoiceEventsStateForTests();
    vi.useRealTimers();
  });

  describe('negotiation', () => {
    it('requests spoken_confirm_v1 and never the obsolete draft capability', async () => {
      harness();
      await h.start();
      const caps = h.sockets[0].helloMessages[0].capabilities as string[];
      expect(caps).toContain('spoken_confirm_v1');
      expect(caps).not.toContain('draft');
      expect(h.controller.getState().spokenConfirmGranted).toBe(true);
      expect(h.controller.getState().spokenUnsupportedNotice).toBeNull();
    });
  });

  describe('hands-free journey with zero screen actions (mock Hub trace)', () => {
    it('spoken request -> readback -> played-frame acks -> spoken confirm -> receipt, without any other gesture', async () => {
      harness();
      await h.start(); // the only gesture: capture was already active
      const sock = h.socket();

      // 1. Spoken request.
      await h.feed([silence(200), speech(1500), silence(1500)]);
      expect(sock.inputStarts).toHaveLength(1);
      const requestId = String(sock.inputStarts[0].utterance_id);

      // 2. Hub reads the message back (3 frames). Completion is acknowledged
      // only from frames the worklet actually rendered.
      playback(sock, 'pb_readback', 1, 3);
      expect(h.controller.getState().playbackActive).toBe(true);
      expect(acks(sock).filter((a) => a.status === 'completed')).toHaveLength(0);
      h.audio.renderedCallback?.(1, 0);
      h.audio.renderedCallback?.(1, 1);
      expect(acks(sock).filter((a) => a.status === 'completed')).toHaveLength(0);
      h.audio.renderedCallback?.(1, 2);
      const completed = acks(sock).filter((a) => a.status === 'completed');
      expect(completed).toEqual([{ status: 'completed', seq: 2, playback_id: 'pb_readback' }]);
      // Cumulative progress never claims a frame beyond what rendered.
      expect(Math.max(...acks(sock).map((a) => a.seq))).toBe(2);

      // 3. Spoken confirmation on the same, still-open capture, after an
      // explicit controlled wait beyond the 700 ms echo tail plus margin.
      const ackAt = sock.sent.find(
        (r) => r.control?.type === 'playback.ack' && r.control.status === 'completed'
      )!.atMs;
      const firstStreamId = Number(sock.inputStarts[0].stream_id);
      await vi.advanceTimersByTimeAsync(1000);
      await h.feed([speech(900), silence(1500)]);
      expect(sock.inputStarts).toHaveLength(2);
      const second = sock.inputStarts[1];
      const confirmId = String(second.utterance_id);
      expect(confirmId).not.toBe(requestId);
      const secondAt = sock.sent.find((r) => r.control === second)!.atMs;
      expect(secondAt - ackAt).toBeGreaterThanOrEqual(700 + 300);
      expect(Number(second.stream_id)).toBeGreaterThan(firstStreamId);
      const confirmFrames = inputFrames(sock).filter(
        (f) => f.streamId === Number(second.stream_id)
      );
      expect(confirmFrames.length).toBeGreaterThan(0);
      expect([0, 1]).toContain(confirmFrames[0]!.sequence);

      // 4. Receipt, spoken back.
      sock.receive(
        JSON.stringify({
          v: 1,
          type: 'tool.result',
          epoch: 1,
          request_id: 'req_1',
          utterance_id: confirmId,
          outcome: 'accepted',
          message_id: 'msg_1',
        })
      );
      playback(sock, 'pb_receipt', 2, 1);
      h.audio.renderedCallback?.(2, 0);
      expect(
        acks(sock).some((a) => a.playback_id === 'pb_receipt' && a.status === 'completed')
      ).toBe(true);

      // Zero screen actions and no restart: one mic grant, one capture, no bypass frames.
      expect(h.audio.acquireCalls).toBe(1);
      expect(h.audio.workletStarts).toBe(1);
      expect(h.audio.workletStops).toBe(0);
      expect(obsoleteSendFrames(sock)).toEqual([]);
      expect(sock.controls('card.action')).toEqual([]);
      expect(h.controller.getState().receipts).toHaveLength(1);
    });

    it('sends an interrupted (never completed) ack when output is suspended before the last frame plays', async () => {
      harness();
      await h.start();
      const sock = h.socket();
      playback(sock, 'pb_readback', 1, 3);
      h.audio.renderedCallback?.(1, 0);
      h.audio.renderedCallback?.(1, 1);
      // The last frame is queued but the context suspends/interrupts before it plays.
      expect(h.audio.interruptionListener).toBeTypeOf('function');
      h.audio.interruptionListener?.();

      const afterInterrupt = acks(sock);
      expect(afterInterrupt.some((a) => a.status === 'interrupted')).toBe(true);
      expect(afterInterrupt.some((a) => a.status === 'completed')).toBe(false);
      expect(h.controller.getState().playbackActive).toBe(false);
      expect(h.audio.flushedMinGenerations.at(-1)).toBe(2);

      // Output resumes and the stale queued frame renders late: still no completion.
      h.audio.renderedCallback?.(1, 2);
      expect(acks(sock).some((a) => a.status === 'completed')).toBe(false);

      // A confirmation spoken while the output was down is not a send path in
      // the browser: it carries no frame beyond ordinary input and nothing else.
      await h.feed([silence(200), speech(900), silence(1500)]);
      expect(obsoleteSendFrames(sock)).toEqual([]);
      expect(sock.controls('tool.result')).toEqual([]);
    });
  });

  describe('echo tail timing (mock Hub trace; Hub-side fence verdicts live in the Go suites)', () => {
    const ECHO_TAIL_MS = 700;
    const MARGIN_MS = 300;

    /** Plays a readback, renders its last frame and returns the controlled ack time. */
    async function readbackAck(): Promise<number> {
      await h.start();
      const sock = h.socket();
      playback(sock, 'pb_readback', 1, 3);
      h.audio.renderedCallback?.(1, 0);
      h.audio.renderedCallback?.(1, 1);
      h.audio.renderedCallback?.(1, 2);
      const completed = sock.sent.find(
        (r) => r.control?.type === 'playback.ack' && r.control.status === 'completed'
      );
      expect(completed).toBeDefined();
      return completed!.atMs;
    }

    it('a fresh request beyond the echo tail starts a new stream at sequence 0 or 1', async () => {
      harness();
      const ackAt = await readbackAck();
      const sock = h.socket();
      const firstStreamId = Number(sock.inputStarts.at(-1)?.stream_id ?? 0);

      // Explicit controlled time: well past the 700 ms tail plus margin.
      await vi.advanceTimersByTimeAsync(ECHO_TAIL_MS + MARGIN_MS);
      await h.feed([speech(900), silence(1500)]);

      const starts = sock.inputStarts;
      const fresh = starts.at(-1)!;
      const freshAt = sock.sent.find((r) => r.control === fresh)!.atMs;
      expect(freshAt - ackAt).toBeGreaterThanOrEqual(ECHO_TAIL_MS + MARGIN_MS);
      expect(Number(fresh.stream_id)).toBeGreaterThan(firstStreamId);
      const frames = inputFrames(sock).filter((f) => f.streamId === Number(fresh.stream_id));
      expect(frames.length).toBeGreaterThan(0);
      expect([0, 1]).toContain(frames[0]!.sequence);
    });

    it('an early response inside the tail is sent as it happened: not delayed, not relabeled', async () => {
      harness();
      const ackAt = await readbackAck();
      const sock = h.socket();
      const priorStarts = sock.inputStarts.length;

      // Speech begins 100 ms after the final ack, inside the echo tail.
      await vi.advanceTimersByTimeAsync(100);
      await h.feed([speech(900), silence(1500)]);

      expect(sock.inputStarts.length).toBe(priorStarts + 1);
      const early = sock.inputStarts.at(-1)!;
      const earlyAt = sock.sent.find((r) => r.control === early)!.atMs;
      // The browser neither holds the audio until the tail ends nor marks it as late:
      // the Hub fence alone decides, so the early stream must not be able to succeed there.
      expect(earlyAt - ackAt).toBeLessThan(ECHO_TAIL_MS);
      const frames = inputFrames(sock).filter((f) => f.streamId === Number(early.stream_id));
      expect([0, 1]).toContain(frames[0]!.sequence);
      expect(sock.controls('card.action')).toEqual([]);
      expect(obsoleteSendFrames(sock)).toEqual([]);
    });
  });

  describe('spoken_send_verification notice', () => {
    it('is null for true and absent, and set once for explicit false', async () => {
      for (const v of [true, undefined]) {
        harness({ spokenSendVerification: v });
        await h.start();
        expect(h.controller.getState().spokenSendUnavailableNotice).toBeNull();
      }
      harness({ spokenSendVerification: false });
      await h.start();
      expect(h.controller.getState().spokenSendUnavailableNotice).toBe(
        SPOKEN_SEND_UNAVAILABLE_COPY
      );
      expect(h.controller.getState().spokenUnsupportedNotice).toBeNull();
    });

    it('is not shown when spoken_confirm_v1 is not granted (legacy notice wins)', async () => {
      harness({ spokenConfirm: false, spokenSendVerification: false });
      await h.start();
      const state = h.controller.getState();
      expect(state.spokenUnsupportedNotice).toBe(SPOKEN_UNSUPPORTED_COPY);
      expect(state.spokenSendUnavailableNotice).toBeNull();
    });

    it('stays idempotent on a duplicate ready, fences equal-epoch flag flips, clears on disconnect and follows reconnect changes', async () => {
      harness({ spokenSendVerification: false });
      await h.start();
      const first = h.socket();
      first.completeHandshake({ spokenSendVerification: false });
      expect(h.controller.getState().spokenSendUnavailableNotice).toBe(
        SPOKEN_SEND_UNAVAILABLE_COPY
      );
      // Equal-epoch session.ready with changed flags must be fenced and must not clear the notice.
      first.completeHandshake({ spokenSendVerification: true });
      expect(h.controller.getState().spokenSendUnavailableNotice).toBe(
        SPOKEN_SEND_UNAVAILABLE_COPY
      );
      h.controller.disconnect();
      expect(h.controller.getState().spokenSendUnavailableNotice).toBeNull();

      // Reconnecting on a fresh socket and advancing epochs follows legitimate capability changes.
      await h.controller.connect();
      await vi.advanceTimersByTimeAsync(0);
      expect(h.controller.getState().spokenSendUnavailableNotice).toBe(
        SPOKEN_SEND_UNAVAILABLE_COPY
      );
      const second = h.socket();
      second.completeHandshake({ spokenSendVerification: true, epoch: 2 });
      expect(h.controller.getState().spokenSendUnavailableNotice).toBeNull();
      second.completeHandshake({ spokenSendVerification: false, epoch: 3 });
      expect(h.controller.getState().spokenSendUnavailableNotice).toBe(
        SPOKEN_SEND_UNAVAILABLE_COPY
      );
      h.controller.disconnect();
      expect(h.controller.getState().spokenSendUnavailableNotice).toBeNull();
    });

    it('emits no audio or dispatch and leaves non-send capture working', async () => {
      harness({ spokenSendVerification: false });
      await h.start();
      const sock = h.socket();
      expect(sock.frameCount).toBe(0);
      expect(h.controller.getState().micState).not.toBe('mic_off');
      await h.feed([silence(200), speech(1500), silence(1500)]);
      expect(sock.inputStarts.length).toBeGreaterThan(0);
      expect(sock.controls('card.action')).toEqual([]);
      expect(obsoleteSendFrames(sock)).toEqual([]);
    });
  });

  describe('new browser on a Hub without spoken_confirm_v1', () => {
    it('never opens a send-capable stream, restarts the mic or shows a Send bypass', async () => {
      harness({ spokenConfirm: false });
      await h.start();
      const sock = h.socket();
      const state = h.controller.getState();
      expect(state.spokenConfirmGranted).toBe(false);
      expect(state.spokenUnsupportedNotice).toBe(SPOKEN_UNSUPPORTED_COPY);
      expect(state.micState).toBe('mic_off');
      expect(sock.inputStarts).toHaveLength(0);
      expect(sock.frameCount).toBe(0);
      expect(h.audio.allTracksStopped).toBe(true);
      const acquired = h.audio.acquireCalls;
      expect(acquired).toBeLessThanOrEqual(1);

      // Speech is ignored, a retry is refused before the mic is requested again, time passes.
      await h.feed([speech(1500), silence(1500)]);
      await h.controller.toggleTalk();
      await vi.advanceTimersByTimeAsync(30_000);
      expect(h.audio.acquireCalls).toBe(acquired);
      expect(sock.inputStarts).toHaveLength(0);
      expect(sock.frameCount).toBe(0);
      expect(obsoleteSendFrames(sock)).toEqual([]);
      expect(h.controller.getState().micState).toBe('mic_off');
    });

    it('refuses push-to-talk on an already-connected legacy Hub before the mic is requested', async () => {
      harness({ spokenConfirm: false });
      await h.controller.connect();
      await vi.advanceTimersByTimeAsync(0);
      await h.controller.beginPushToTalk();
      expect(h.audio.acquireCalls).toBe(0);
      expect(h.socket().inputStarts).toHaveLength(0);
      expect(h.controller.getState().micState).toBe('mic_off');
    });
  });

  describe('deliberate Chat handoff', () => {
    it('stops capture, closes the session so pending approval lapses, and clears sensitive captions', async () => {
      harness();
      await h.start();
      const sock = h.socket();
      sock.receive(
        JSON.stringify({
          v: 1,
          type: 'caption.update',
          epoch: 1,
          speaker: 'assistant',
          span_id: 'span_1',
          seq: 1,
          text: 'To Scout. Message synthetic body.',
          final: true,
        })
      );
      expect(h.controller.getState().captions).toHaveLength(1);

      h.controller.prepareChatHandoff();

      const state = h.controller.getState();
      expect(state.captions).toEqual([]);
      expect(state.micState).toBe('mic_off');
      expect(state.connectionState).not.toBe('connected');
      expect(h.audio.allTracksStopped).toBe(true);
      expect(
        sock.controls('session.close').length + (sock.readyState === 3 ? 1 : 0)
      ).toBeGreaterThan(0);
      // Nothing was sent on the way out and nothing restarts.
      expect(obsoleteSendFrames(sock)).toEqual([]);
      await vi.advanceTimersByTimeAsync(30_000);
      expect(h.sockets).toHaveLength(1);
      expect(h.audio.acquireCalls).toBe(1);
    });
  });
});
