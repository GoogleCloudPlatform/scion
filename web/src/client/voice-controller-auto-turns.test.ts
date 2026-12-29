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

import { readFileSync, writeFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  createAutoHarness,
  transcriptOf,
  type AutoHarness,
  type RecordingSocket,
} from './testing/voice-fakes.js';
import {
  mixPcm,
  noise,
  renderScript,
  renderSegment,
  silence,
  toFrames,
  tone,
} from './testing/synthetic-pcm.js';
import { BINARY_FRAME_HEADER_SIZE, defaultAudioFormat } from './voice-protocol.js';
import { hydrateVoicePreferences, resetVoiceEventsStateForTests } from './voice-events.js';

const TRANSCRIPT_DIR = resolve(process.cwd(), 'src/client/testdata/voice-turn-transcripts');

/** Compares (or, with UPDATE_VOICE_TRANSCRIPTS=1, rewrites) a committed scenario transcript. */
function checkTranscript(name: string, description: string, socket: RecordingSocket): void {
  const doc = { scenario: name, description, events: transcriptOf(socket) };
  const file = resolve(TRANSCRIPT_DIR, `${name}.json`);
  if (process.env.UPDATE_VOICE_TRANSCRIPTS) {
    writeFileSync(file, JSON.stringify(doc, null, 2) + '\n');
  }
  expect(doc).toEqual(JSON.parse(readFileSync(file, 'utf8')));
}

const speech = (ms: number) => tone(-20, ms);

function setVisibility(state: 'visible' | 'hidden'): void {
  Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => state });
  document.dispatchEvent(new Event('visibilitychange'));
}

const toolResult = (utterance: string, request: string) =>
  JSON.stringify({
    v: 1,
    type: 'tool.result',
    epoch: 1,
    request_id: request,
    utterance_id: utterance,
    outcome: 'accepted',
    message_id: `msg_${request}`,
  });

describe('hands-free listening', () => {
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
    setVisibility('visible');
  });

  afterEach(() => {
    while (open.length > 0) open.pop()!.controller.destroyForTests();
    resetVoiceEventsStateForTests();
    vi.useRealTimers();
    setVisibility('visible');
  });

  describe('consecutive turns', () => {
    it('keeps one microphone capture alive across two spoken turns', async () => {
      harness();
      await h.start();
      expect(h.controller.getState().micState).toBe('on_device');
      await h.feed([silence(200), speech(1500), silence(1500)]);
      expect(h.controller.getState().micState).toBe('on_device');
      expect(h.controller.getState().turnPhase).toBe('listening');
      await h.feed([speech(1200), silence(1500)]);

      const sock = h.socket();
      expect(h.audio.acquireCalls).toBe(1);
      expect(h.audio.workletStarts).toBe(1);
      expect(h.audio.workletStops).toBe(0);
      expect(h.audio.streams[0].tracks[0].stop).not.toHaveBeenCalled();
      expect(sock.inputStarts).toHaveLength(2);
      expect(sock.inputEnds.map((e) => [e.disposition, e.reason])).toEqual([
        ['commit', 'eof'],
        ['commit', 'eof'],
      ]);
      const ids = sock.inputStarts.map((m) => m.utterance_id);
      expect(new Set(ids).size).toBe(2);
      expect(sock.inputEnds.map((e) => e.utterance_id)).toEqual(ids);
      expect(sock.inputStarts.every((m) => m.trigger === 'toggle')).toBe(true);
      expect(h.controller.getState().pendingTurns).toBe(2);
      checkTranscript(
        'two-consecutive-turns',
        'One listening session: two spoken turns separated by silence; each ends on its own.',
        sock
      );
    });

    it('sends no audio between turns beyond the trailing silence of the first', async () => {
      harness();
      await h.start();
      await h.feed([speech(1000), silence(1500)]);
      const framesAtEnd = h.socket().frameCount;
      await h.feed([silence(5000)]);
      expect(h.socket().frameCount).toBe(framesAtEnd);
    });

    it('resolves pending turns as receipts arrive', async () => {
      harness();
      await h.start();
      await h.feed([speech(1000), silence(1500), speech(1000), silence(1500)]);
      const ids = h.socket().inputStarts.map((m) => String(m.utterance_id));
      h.socket().receive(toolResult(ids[0], 'req_1'));
      expect(h.controller.getState().pendingTurns).toBe(1);
      h.socket().receive(toolResult(ids[1], 'req_2'));
      expect(h.controller.getState().pendingTurns).toBe(0);
    });
  });

  describe('hesitation and noise', () => {
    it('does not end the turn at a mid-sentence pause', async () => {
      harness();
      await h.start();
      await h.feed([silence(200), speech(1500), silence(700), speech(1200), silence(1500)]);
      const sock = h.socket();
      expect(sock.inputStarts).toHaveLength(1);
      expect(sock.inputEnds).toHaveLength(1);
      expect(sock.inputEnds[0].disposition).toBe('commit');
      checkTranscript(
        'mid-sentence-hesitation',
        'A 700 ms pause inside a sentence does not end the turn: one start, one commit.',
        sock
      );
    });

    it('does not commit just before the end-silence boundary and commits at it', async () => {
      harness();
      await h.start();
      await h.feed([speech(1500), silence(1180)]);
      expect(h.socket().inputEnds).toHaveLength(0);
      await h.feed([silence(20)]);
      expect(h.socket().inputEnds).toHaveLength(1);
    });

    it('sends nothing for background noise alone', async () => {
      harness();
      await h.start();
      await h.feed([noise(5, -50, 10_000)]);
      expect(h.socket().inputStarts).toHaveLength(0);
      expect(h.socket().frameCount).toBe(0);
    });

    it('drops a very short burst locally with no commit', async () => {
      harness();
      await h.start();
      await h.feed([silence(300), speech(260), silence(1500)]);
      const sock = h.socket();
      expect(sock.inputEnds.every((e) => e.disposition === 'discard')).toBe(true);
      expect(h.controller.getState().pendingTurns).toBe(0);
    });
  });

  describe('exactly one end per utterance', () => {
    it('finishing just before the endpoint frame commits once', async () => {
      harness();
      await h.start();
      await h.feed([speech(1500), silence(1180)]);
      h.controller.finishListening();
      await h.feed([silence(100)]);
      const ends = h.socket().inputEnds;
      expect(ends).toHaveLength(1);
      expect(ends[0]).toMatchObject({ disposition: 'commit', reason: 'stop' });
      expect(h.controller.getState().micState).toBe('mic_off');
    });

    it('finishing right after the endpoint commits only the endpoint', async () => {
      harness();
      await h.start();
      await h.feed([speech(1500), silence(1200)]);
      h.controller.finishListening();
      await vi.advanceTimersByTimeAsync(500);
      const ends = h.socket().inputEnds;
      expect(ends).toHaveLength(1);
      expect(ends[0]).toMatchObject({ disposition: 'commit', reason: 'eof' });
    });

    it('a click on the mic while speech is open commits once and stops listening', async () => {
      harness();
      await h.start();
      await h.feed([speech(1500)]);
      await h.controller.toggleTalk();
      await vi.advanceTimersByTimeAsync(200);
      expect(h.socket().inputEnds).toHaveLength(1);
      expect(h.socket().inputEnds[0]).toMatchObject({ disposition: 'commit', reason: 'stop' });
      expect(h.audio.allTracksStopped).toBe(true);
      checkTranscript(
        'finish-while-speaking',
        'Clicking the microphone during speech commits once with reason stop and stops listening.',
        h.socket()
      );
    });

    it('a tap between turns stops cleanly with no extra commit', async () => {
      harness();
      await h.start();
      await h.feed([speech(1500), silence(1500)]);
      await vi.advanceTimersByTimeAsync(200);
      const before = h.socket().inputEnds.length;
      expect(before).toBe(1);
      expect(h.controller.getState().turnPhase).toBe('listening');
      await h.controller.toggleTalk();
      await vi.advanceTimersByTimeAsync(500);
      const ends = h.socket().inputEnds;
      expect(ends).toHaveLength(1);
      expect(ends[0]).toMatchObject({ disposition: 'commit', reason: 'eof' });
      expect(h.controller.getState().micState).toBe('mic_off');
      expect(h.audio.allTracksStopped).toBe(true);
    });

    it('a tap on the same tick as the endpoint commits exactly once', async () => {
      harness();
      await h.start();
      await h.feed([speech(1500), silence(1190)]);
      await h.controller.toggleTalk();
      await h.feed([silence(200)]);
      await vi.advanceTimersByTimeAsync(500);
      const commits = h.socket().inputEnds.filter((e) => e.disposition === 'commit');
      expect(commits).toHaveLength(1);
      expect(h.controller.getState().micState).toBe('mic_off');
    });

    it('Escape right after the endpoint keeps the committed turn and sends nothing more', async () => {
      harness();
      await h.start();
      await h.feed([speech(1500), silence(1200)]);
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }));
      await vi.advanceTimersByTimeAsync(500);
      const ends = h.socket().inputEnds;
      expect(ends.filter((e) => e.disposition === 'commit')).toHaveLength(1);
      expect(ends).toHaveLength(1);
    });

    it('finishing a burst too short to count discards instead of committing', async () => {
      harness();
      await h.start();
      await h.feed([silence(300), speech(260)]);
      h.controller.finishListening();
      await vi.advanceTimersByTimeAsync(100);
      expect(h.socket().inputEnds.every((e) => e.disposition === 'discard')).toBe(true);
    });
  });

  describe('microphone off during a pending pause', () => {
    async function pendingPause(): Promise<void> {
      await h.start();
      await h.feed([speech(1500), silence(600)]);
      expect(h.controller.getState().turnPhase).toBe('finalizing');
    }
    async function expectFrozen(): Promise<void> {
      const total = h.socket().totalSent;
      await vi.advanceTimersByTimeAsync(10_000);
      h.audio.emitPcm?.(new Uint8Array(960));
      for (let i = 0; i < 100; i++) h.audio.emitPcm?.(new Uint8Array(960));
      await vi.advanceTimersByTimeAsync(1000);
      expect(h.socket().totalSent).toBe(total);
      expect(h.audio.allTracksStopped).toBe(true);
      expect(h.audio.emitPcm).toBeNull();
      expect(vi.getTimerCount()).toBe(0);
    }

    it('discards the pending speech when the microphone is turned off', async () => {
      harness();
      await pendingPause();
      h.controller.micOff();
      await vi.advanceTimersByTimeAsync(0);
      const ends = h.socket().inputEnds;
      expect(ends.filter((e) => e.disposition === 'commit')).toHaveLength(0);
      expect(ends).toHaveLength(1);
      expect(ends[0]).toMatchObject({ disposition: 'discard', reason: 'cancel' });
      await expectFrozen();
      checkTranscript(
        'mic-off-during-pause',
        'Speech then a 600 ms pause; mic off discards once and nothing more is ever sent.',
        h.socket()
      );
    });

    it('discards the pending speech on Escape', async () => {
      harness();
      await pendingPause();
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }));
      await vi.advanceTimersByTimeAsync(0);
      expect(h.socket().inputEnds.filter((e) => e.disposition === 'commit')).toHaveLength(0);
      expect(h.controller.getState().micState).toBe('mic_off');
      await expectFrozen();
    });

    it('commits exactly once when finishing during the pause', async () => {
      harness();
      await pendingPause();
      h.controller.finishListening();
      await vi.advanceTimersByTimeAsync(500);
      const ends = h.socket().inputEnds;
      expect(ends).toHaveLength(1);
      expect(ends[0]).toMatchObject({ disposition: 'commit', reason: 'stop' });
      // The committed turn is still pending, so the session heartbeat stays; resolve it first.
      h.socket().receive(toolResult(String(ends[0].utterance_id), 'req_1'));
      await expectFrozen();
    });
  });

  describe('local buffering against the Hub frame limit', () => {
    it('drains frames buffered before the socket was ready within the paced budget', async () => {
      harness({ holdHandshake: true });
      const started = h.controller.toggleTalk();
      await vi.advanceTimersByTimeAsync(0);
      // 2 s of speech arrives while the connection is still being set up.
      await h.feed([speech(2000)]);
      expect(h.sockets).toHaveLength(1);
      await vi.advanceTimersByTimeAsync(0);
      await vi.advanceTimersByTimeAsync(0);
      h.sockets[0].completeHandshake();
      await started;
      await h.feed([speech(500), silence(1500)]);
      await vi.advanceTimersByTimeAsync(5000);

      const sock = h.sockets[0];
      const frameTimes = sock.sent.filter((r) => r.binary).map((r) => r.atMs);
      expect(frameTimes.length).toBeGreaterThan(100);
      // No more than the burst in one instant and no more than rate + burst per second.
      const perInstant = new Map<number, number>();
      for (const t of frameTimes) perInstant.set(t, (perInstant.get(t) ?? 0) + 1);
      expect(Math.max(...perInstant.values())).toBeLessThanOrEqual(40);
      for (let i = 0; i < frameTimes.length; i++) {
        const inWindow = frameTimes.filter((t) => t >= frameTimes[i] && t < frameTimes[i] + 1000);
        expect(inWindow.length).toBeLessThanOrEqual(140);
      }
      // Order preserved: start, contiguous frames, then one commit.
      const seqs = sock.sent
        .filter((r) => r.binary)
        .map((r) => new DataView(r.binary!).getUint32(0, false));
      expect(seqs.length).toBe(frameTimes.length);
      expect(sock.inputStarts).toHaveLength(1);
      expect(sock.inputEnds).toHaveLength(1);
      expect(sock.inputEnds[0].disposition).toBe('commit');
      const startIdx = sock.sent.findIndex((r) => r.control?.type === 'input.start');
      const endIdx = sock.sent.findIndex((r) => r.control?.type === 'input.end');
      expect(sock.sent.slice(startIdx + 1, endIdx).every((r) => r.binary)).toBe(true);
    });

    it('stops visibly instead of silently clipping when the backlog bound is exceeded', async () => {
      harness({ holdHandshake: true });
      void h.controller.toggleTalk();
      await vi.advanceTimersByTimeAsync(0);
      await h.feed([speech(12_000)]);
      const state = h.controller.getState();
      expect(state.micState).toBe('mic_off');
      expect(state.micOffReason).toContain('could not be sent fast enough');
      expect(h.audio.allTracksStopped).toBe(true);
    });
  });

  describe('timers', () => {
    it('keeps a silent listening session alive with bounded heartbeats and then stops it', async () => {
      harness();
      await h.start();
      const hb = () => h.socket().controls('activity.update').length;
      await vi.advanceTimersByTimeAsync(60_000);
      expect(hb()).toBe(3);
      await vi.advanceTimersByTimeAsync(60_000);
      expect(hb()).toBe(6);
      expect(h.controller.getState().micState).toBe('on_device');
      expect(h.socket().inputStarts).toHaveLength(0);
      await vi.advanceTimersByTimeAsync(180_000);
      const state = h.controller.getState();
      expect(state.micState).toBe('mic_off');
      expect(state.micOffReason).toContain('5 minutes');
      expect(h.audio.allTracksStopped).toBe(true);
      expect(h.socket().inputEnds).toHaveLength(0);
      const after = hb();
      await vi.advanceTimersByTimeAsync(120_000);
      expect(hb()).toBe(after);
      expect(vi.getTimerCount()).toBe(0);
    });

    it('keeps heartbeating while a committed turn is pending and stops afterwards', async () => {
      harness();
      await h.start();
      await h.feed([speech(1000), silence(1500)]);
      h.controller.micOff();
      const utt = String(h.socket().inputStarts[0].utterance_id);
      const hb = () => h.socket().controls('activity.update').length;
      const before = hb();
      await vi.advanceTimersByTimeAsync(60_000);
      expect(hb()).toBeGreaterThanOrEqual(before + 3);
      expect(h.socket().controls('session.close')).toHaveLength(0);
      h.socket().receive(toolResult(utt, 'req_1'));
      expect(vi.getTimerCount()).toBe(0);
      const settled = hb();
      await vi.advanceTimersByTimeAsync(120_000);
      expect(hb()).toBe(settled);
    });

    it('warns at 90 s and stops unsent at 110 s without committing or splitting', async () => {
      harness();
      await h.start();
      await h.feed([speech(89_000)]);
      expect(h.controller.getState().longMessageWarning).toBe(false);
      await h.feed([speech(2000)]);
      expect(h.controller.getState().longMessageWarning).toBe(true);
      expect(h.controller.getState().micState).toBe('sending');
      await h.feed([speech(20_000)]);
      const state = h.controller.getState();
      expect(state.micState).toBe('mic_off');
      expect(state.micOffReason).toContain('nothing was sent');
      const sock = h.socket();
      expect(sock.inputStarts).toHaveLength(1);
      expect(sock.inputEnds).toHaveLength(1);
      expect(sock.inputEnds[0]).toMatchObject({ disposition: 'discard', reason: 'cancel' });
      expect(h.controller.notSentUtteranceIds).toContain(String(sock.inputStarts[0].utterance_id));
      expect(h.audio.allTracksStopped).toBe(true);
      expect(sock.readyState).toBe(1);
      // Continued speech cannot start a continuation request.
      await h.feed([speech(3000)]);
      expect(sock.inputStarts).toHaveLength(1);
    });

    it('lets the user finish at 100 s with one commit', async () => {
      harness();
      await h.start();
      await h.feed([speech(100_000)]);
      h.controller.finishListening();
      await vi.advanceTimersByTimeAsync(10_000);
      expect(h.socket().inputEnds).toHaveLength(1);
      expect(h.socket().inputEnds[0].disposition).toBe('commit');
    });

    it('stops before the Hub cap when buffered audio delays the transport', async () => {
      harness({ holdHandshake: true });
      void h.controller.toggleTalk();
      await vi.advanceTimersByTimeAsync(0);
      await h.feed([speech(8000)]);
      // Connection becomes ready late; the 5 s backlog counts against the recording budget.
      expect(h.controller.getState().micState).toBe('sending');
      // Wall clock keeps moving without media.
      await vi.advanceTimersByTimeAsync(105_000);
      await h.feed([speech(100)]);
      expect(h.controller.getState().micState).toBe('mic_off');
    });

    it('turns the microphone off in the same tick the socket closes', async () => {
      harness();
      await h.start();
      await h.feed([speech(1000)]);
      const sock = h.socket();
      sock.drop();
      const state = h.controller.getState();
      expect(state.micState).toBe('mic_off');
      expect(state.micOffReason).toContain('connection was lost');
      expect(h.audio.allTracksStopped).toBe(true);
      const total = sock.totalSent;
      await vi.advanceTimersByTimeAsync(120_000);
      h.audio.emitPcm?.(new Uint8Array(960));
      expect(sock.totalSent).toBe(total);
      expect(vi.getTimerCount()).toBe(0);
      // No automatic resume: a new gesture is required.
      expect(h.audio.acquireCalls).toBe(1);
    });

    it('stops listening when the hub closes the session for idleness', async () => {
      harness();
      await h.start();
      h.socket().receive(
        JSON.stringify({ v: 1, type: 'session.close', code: 'idle_timeout', reason: 'idle' })
      );
      h.socket().drop(1000, 'idle');
      expect(h.controller.getState().micState).toBe('mic_off');
      expect(h.audio.allTracksStopped).toBe(true);
    });
  });

  describe('stop before the connection is ready', () => {
    const stopVariants: Array<[string, () => void]> = [
      ['finish', () => void h.controller.toggleTalk()],
      ['hidden tab', () => setVisibility('hidden')],
    ];
    for (const [label, stop] of stopVariants) {
      it(`settles a committed turn as not sent and never carries it into a later session (${label})`, async () => {
        harness({ holdHandshake: true });
        const started = h.controller.toggleTalk();
        await vi.advanceTimersByTimeAsync(0);
        await h.feed([speech(1000), silence(1500)]);
        stop();
        await vi.advanceTimersByTimeAsync(0);
        h.sockets[0].completeHandshake();
        await started;
        await vi.advanceTimersByTimeAsync(5000);

        const c = h.controller;
        expect(c.getState().micState).toBe('mic_off');
        expect(c.getState().pendingTurns).toBe(0);
        expect(c.notSentUtteranceIds).toHaveLength(1);
        expect(h.sockets[0].inputStarts).toHaveLength(0);

        setVisibility('visible');
        await h.start();
        await vi.advanceTimersByTimeAsync(5000);
        for (const sock of h.sockets) {
          expect(sock.inputStarts).toHaveLength(0);
          expect(sock.inputEnds).toHaveLength(0);
        }
      });
    }
  });

  describe('turns that end in an error', () => {
    const errorFor = (stage: string, utterance: string) =>
      JSON.stringify({
        v: 1,
        type: 'session.error',
        epoch: 1,
        code: 'provider_error',
        stage,
        message: 'failed',
        recoverable: true,
        utterance_id: utterance,
      });

    for (const stage of ['planning', 'dispatch', 'turn_not_executed']) {
      it(`settles the pending turn on a ${stage} error so the keepalive stops`, async () => {
        harness();
        await h.start();
        await h.feed([speech(1000), silence(1500)]);
        const u1 = String(h.socket().inputStarts[0].utterance_id);
        expect(h.controller.getState().pendingTurns).toBe(1);
        h.socket().receive(errorFor(stage, u1));
        expect(h.controller.getState().pendingTurns).toBe(0);
        h.controller.micOff();
        await vi.advanceTimersByTimeAsync(0);
        expect(vi.getTimerCount()).toBe(0);
      });
    }

    it('bounds the keepalive for a turn that never settles once the mic is off', async () => {
      harness();
      await h.start();
      await h.feed([speech(1000), silence(1500)]);
      h.controller.micOff();
      await vi.advanceTimersByTimeAsync(0);
      expect(h.controller.getState().pendingTurns).toBe(1);
      const heartbeats = () =>
        h.socket().sent.filter((r) => r.control?.type === 'activity.update').length;
      await vi.advanceTimersByTimeAsync(10 * 60_000);
      const atCap = heartbeats();
      await vi.advanceTimersByTimeAsync(10 * 60_000);
      expect(heartbeats()).toBe(atCap);
      expect(vi.getTimerCount()).toBe(0);
    });
  });

  describe('disconnect reporting', () => {
    it('reports committed turns as unknown and the open capture as not sent', async () => {
      harness();
      await h.start();
      await h.feed([speech(1000), silence(1500), speech(1000), silence(1500), speech(800)]);
      const sock = h.socket();
      const [u1, u2, u3] = sock.inputStarts.map((m) => String(m.utterance_id));
      expect(u3).toBeDefined();
      sock.drop();
      const c = h.controller;
      expect([...c.unknownUtteranceIds]).toEqual([u1, u2]);
      expect([...c.notSentUtteranceIds]).toEqual([u3]);
      expect(c.getState().pendingTurns).toBe(2);
      // Nothing is re-sent on its own.
      const total = sock.totalSent;
      await vi.advanceTimersByTimeAsync(60_000);
      expect(sock.totalSent).toBe(total);
    });

    it('marks a turn the hub refused as not sent', async () => {
      harness();
      await h.start();
      await h.feed([speech(1000), silence(1500)]);
      const u1 = String(h.socket().inputStarts[0].utterance_id);
      h.socket().receive(
        JSON.stringify({
          v: 1,
          type: 'session.error',
          epoch: 1,
          code: 'policy_violation',
          stage: 'turn_busy',
          message: 'busy',
          recoverable: true,
          utterance_id: u1,
        })
      );
      expect([...h.controller.notSentUtteranceIds]).toEqual([u1]);
      expect(h.controller.unknownUtteranceIds).toEqual([]);
    });
  });

  describe('playback echo', () => {
    function startPlayback(sock: RecordingSocket): void {
      sock.receive(
        JSON.stringify({
          v: 1,
          type: 'playback.start',
          epoch: 1,
          playback_id: 'pb_1',
          stream_id: 9,
          generation: 1,
          kind: 'reply',
          audio: defaultAudioFormat(),
          start_seq: 0,
        })
      );
    }
    const leak = (db: number, delayMs: number, ms: number): Int16Array => {
      const lead = renderSegment(noise(3, -55, delayMs));
      const body = renderSegment({ kind: 'speechlike', db, ms: ms - delayMs, hz: 300 });
      const out = new Int16Array(lead.length + body.length);
      out.set(lead);
      out.set(body, lead.length);
      return out;
    };

    it('ignores assistant audio leaking into the microphone', async () => {
      for (const [db, delay] of [
        [-35, 40],
        [-28, 80],
        [-20, 120],
      ] as const) {
        harness();
        await h.start();
        startPlayback(h.socket());
        expect(h.controller.getState().playbackActive).toBe(true);
        await h.feedFrames(toFrames(leak(db, delay, 8000)));
        expect(h.socket().inputStarts).toHaveLength(0);
        expect(h.socket().inputEnds).toHaveLength(0);
        h.controller.destroyForTests();
        open.pop();
      }
    });

    it('would open a turn from the same leakage when no playback is active', async () => {
      harness();
      await h.start();
      await h.feedFrames(toFrames(leak(-28, 600, 3600)));
      expect(h.socket().inputStarts).toHaveLength(1);
    });

    it('treats genuine speech over playback as one barge-in and one utterance', async () => {
      harness();
      await h.start();
      startPlayback(h.socket());
      const leakPcm = leak(-28, 80, 6000);
      const user = new Int16Array(leakPcm.length);
      user.set(renderSegment(tone(-14, 3000, 700)), (2500 * 24000) / 1000);
      await h.feedFrames(toFrames(mixPcm(leakPcm, user)));
      const sock = h.socket();
      expect(sock.inputStarts).toHaveLength(1);
      expect(sock.controls('session.cancel')).toHaveLength(1);
      expect(h.controller.getState().playbackActive).toBe(false);
    });
  });

  describe('ambient noise baseline', () => {
    const WORDS = [
      tone(-20, 500, 300),
      silence(150),
      tone(-20, 600, 500),
      silence(150),
      tone(-20, 500),
    ];
    const mixedFixture = (onsetMs: number): Int16Array => {
      const track = renderScript([silence(onsetMs), ...WORDS, silence(2500)]);
      return mixPcm(
        renderSegment(noise(11, -38, track.length / 24 + 100)).subarray(0, track.length),
        track
      );
    };

    it.each([0, 1500])(
      'keeps the first word of speech in -38 dBFS noise starting at %i ms and commits once',
      async (onsetMs) => {
        harness();
        await h.start();
        const frames = toFrames(mixedFixture(onsetMs));
        await h.feedFrames(frames);
        const sock = h.socket();
        expect(sock.inputStarts).toHaveLength(1);
        expect(sock.inputEnds.map((e) => [e.disposition, e.reason])).toEqual([['commit', 'eof']]);
        const sent = sock.sent
          .filter((r) => r.binary)

          .map((r) => new Uint8Array(r.binary as ArrayBuffer).subarray(BINARY_FRAME_HEADER_SIZE));
        expect(sent.length).toBeGreaterThan(0);
        // First captured frame must align with, or precede, the frame that holds the first word.
        const firstIdx = frames.findIndex(
          (f) => f.length === sent[0].length && f.every((b, i) => b === sent[0][i])
        );
        expect(firstIdx).toBeGreaterThanOrEqual(0);
        expect(firstIdx).toBeLessThanOrEqual(Math.floor(onsetMs / 20));
        // The captured audio is contiguous from there through the end of the utterance.
        sent.forEach((f, i) => expect(frames[firstIdx + i]).toEqual(f));
      }
    );

    describe('before calibration completes (400 ms in)', () => {
      const tone400 = () => [tone(-17, 400, 300)];
      it('Finish classifies and commits buffered speech once', async () => {
        harness();
        await h.start();
        await h.feed(tone400());
        h.controller.finishListening();
        await vi.advanceTimersByTimeAsync(200);
        expect(h.socket().inputStarts).toHaveLength(1);
        expect(h.socket().inputEnds.map((e) => [e.disposition, e.reason])).toEqual([
          ['commit', 'stop'],
        ]);
        expect(h.audio.allTracksStopped).toBe(true);
      });

      it('Finish on noise alone commits nothing', async () => {
        harness();
        await h.start();
        await h.feedFrames(toFrames(renderSegment(noise(5, -38, 400))));
        h.controller.finishListening();
        await vi.advanceTimersByTimeAsync(200);
        expect(h.socket().inputEnds.filter((e) => e.disposition === 'commit')).toHaveLength(0);
        expect(h.audio.allTracksStopped).toBe(true);
      });

      it.each([
        ['Escape', () => window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))],
        ['mic off', () => h.controller.micOff()],
      ])('%s discards buffered speech without committing', async (_name, act) => {
        harness();
        await h.start();
        await h.feed(tone400());
        act();
        await vi.advanceTimersByTimeAsync(200);
        expect(h.socket().inputStarts).toHaveLength(0);
        expect(h.socket().inputEnds).toHaveLength(0);
        expect(h.controller.getState().micState).toBe('mic_off');
      });
    });

    it('commits nothing for -38 dBFS noise alone followed by silence', async () => {
      harness();
      await h.start();
      await h.feedFrames(toFrames(renderSegment(noise(5, -38, 10000))));
      await h.feed([silence(2000)]);
      expect(h.socket().inputStarts).toHaveLength(0);
      expect(h.socket().inputEnds).toHaveLength(0);
    });
  });

  describe('tab visibility', () => {
    it('releases a microphone granted after the tab was hidden', async () => {
      harness();
      let resolveMic!: (s: MediaStream) => void;
      h.audio.acquireImpl = () => new Promise<MediaStream>((r) => (resolveMic = r));
      void h.controller.toggleTalk();
      await vi.advanceTimersByTimeAsync(0);
      setVisibility('hidden');
      const { FakeStream } = await import('./testing/voice-fakes.js');
      const stream = new FakeStream();
      resolveMic(stream as unknown as MediaStream);
      await vi.advanceTimersByTimeAsync(0);
      expect(stream.tracks[0].stop).toHaveBeenCalled();
      expect(h.audio.workletStarts).toBe(0);
      expect(h.sockets.every((s) => s.inputStarts.length === 0)).toBe(true);
      expect(h.controller.getState().micState).toBe('mic_off');
    });

    it('discards speech with a pending endpoint when the tab is hidden', async () => {
      harness();
      await h.start();
      await h.feed([speech(1500), silence(600)]);
      setVisibility('hidden');
      await vi.advanceTimersByTimeAsync(5000);
      const sock = h.socket();
      expect(sock.inputEnds.filter((e) => e.disposition === 'commit')).toHaveLength(0);
      expect(sock.inputEnds).toHaveLength(1);
      const total = sock.totalSent;
      h.audio.emitPcm?.(new Uint8Array(960));
      await vi.advanceTimersByTimeAsync(5000);
      expect(sock.totalSent).toBe(total);
      expect(h.audio.allTracksStopped).toBe(true);
    });

    it('reports away presence when the mic-off notice is sent after the tab was hidden', async () => {
      harness({ holdHandshake: true });
      const started = h.controller.toggleTalk();
      await vi.advanceTimersByTimeAsync(0);
      // 2 s of speech buffered before the connection is ready leaves a paced backlog.
      await h.feed([speech(2000)]);
      await vi.advanceTimersByTimeAsync(0);
      await vi.advanceTimersByTimeAsync(0);
      h.sockets[0].completeHandshake();
      await started;
      // Finish commits the turn, but its frames are still draining when the tab is hidden.
      await h.controller.toggleTalk();
      const sock = h.sockets[0];
      expect(sock.inputEnds).toHaveLength(0);
      setVisibility('hidden');
      await vi.advanceTimersByTimeAsync(5000);

      expect(sock.inputEnds).toHaveLength(1);
      expect(sock.inputEnds[0].disposition).toBe('commit');
      const micOff = sock.controls('activity.update').filter((m) => m.mic_state === 'mic_off');
      expect(micOff.length).toBeGreaterThan(0);
      expect(micOff.every((m) => m.presence === 'away')).toBe(true);
    });

    it('keeps an earlier committed turn, withholds playback, and requires a new gesture', async () => {
      harness();
      await h.start();
      await h.feed([speech(1000), silence(1500)]);
      const sock = h.socket();
      const utt = String(sock.inputStarts[0].utterance_id);
      setVisibility('hidden');
      await vi.advanceTimersByTimeAsync(0);
      expect(h.controller.getState().micState).toBe('mic_off');
      expect(sock.controls('activity.update').some((m) => m.presence === 'away')).toBe(true);

      sock.receive(toolResult(utt, 'req_1'));
      sock.receive(
        JSON.stringify({
          v: 1,
          type: 'playback.start',
          epoch: 1,
          playback_id: 'pb_h',
          stream_id: 9,
          generation: 1,
          kind: 'receipt',
          audio: defaultAudioFormat(),
          start_seq: 0,
        })
      );
      expect(h.controller.getState().receipts).toHaveLength(1);
      expect(h.audio.playbackFrames).toBe(0);

      setVisibility('visible');
      const state = h.controller.getState();
      expect(state.micState).toBe('mic_off');
      expect(state.micOffReason).toContain('tab was hidden');
      expect(h.audio.acquireCalls).toBe(1);
      await h.controller.toggleTalk();
      await vi.advanceTimersByTimeAsync(0);
      expect(h.audio.acquireCalls).toBe(2);
    });
  });

  describe('negotiation and compatibility', () => {
    it('requests automatic turns in the hello only when the experiment is on', async () => {
      harness({ autoEnabled: true });
      await h.start();
      expect(h.sockets[0].helloMessages[0].capabilities).toEqual([
        'continuity',
        'spoken_confirm_v1',
        'direct_answers',
        'offer_status_v1',
        'play_retry_v1',
        'diag_v1',
        'catchup_recap_v1',
        'recall',
        'recall_focus_v1',
        'reply_renderer_v1',
        'reply_state_v1',
        'help_catalog_v1',
        'inbox_read_v1',
        'proactive',
        'proactive_catchup_recap_v1',
        'app_readiness_v1',
        'auto_turns',
      ]);

      harness({ autoEnabled: false });
      await h.controller.connect();
      await vi.advanceTimersByTimeAsync(0);
      expect(h.sockets[0].helloMessages[0].capabilities).toEqual([
        'continuity',
        'spoken_confirm_v1',
        'direct_answers',
        'offer_status_v1',
        'play_retry_v1',
        'diag_v1',
        'catchup_recap_v1',
        'recall',
        'recall_focus_v1',
        'reply_renderer_v1',
        'reply_state_v1',
        'help_catalog_v1',
        'inbox_read_v1',
        'proactive',
        'proactive_catchup_recap_v1',
        'app_readiness_v1',
      ]);
    });

    it('stays in manual toggle behaviour while the experiment is off', async () => {
      harness({ autoEnabled: false });
      await h.controller.toggleTalk();
      await vi.advanceTimersByTimeAsync(0);
      expect(h.controller.getState().micState).toBe('sending');
      await h.feed([speech(400)]);
      await h.controller.toggleTalk();
      const sock = h.socket();
      expect(sock.inputStarts).toHaveLength(1);
      expect(sock.inputEnds).toHaveLength(1);
      expect(sock.inputEnds[0]).toMatchObject({ disposition: 'commit', reason: 'stop' });
      expect(sock.controls('activity.update').map((m) => m.mic_state)).toEqual([
        'sending',
        'mic_off',
      ]);
      expect(h.controller.getState().micState).toBe('mic_off');
      checkTranscript(
        'manual-toggle-unchanged',
        'Manual toggle with the experiment off: start, frames, one commit with reason stop.',
        sock
      );
    });

    it('stays manual when the experiment is on but the saved preference is manual', async () => {
      harness({ autoEnabled: true });
      hydrateVoicePreferences({ voiceMode: 'toggle_talk', voiceTurnDetection: 'manual' });
      await h.controller.toggleTalk();
      await vi.advanceTimersByTimeAsync(0);
      expect(h.controller.getState().micState).toBe('sending');
      expect(h.controller.getState().turnPhase).toBe('idle');
      await h.controller.toggleTalk();
      expect(h.socket().inputEnds[0]).toMatchObject({ disposition: 'commit', reason: 'stop' });
    });

    it('follows the hydrated saved preference to hands-free listening', async () => {
      harness({ autoEnabled: true });
      hydrateVoicePreferences({ voiceMode: 'toggle_talk', voiceTurnDetection: 'auto' });
      await h.start();
      expect(h.controller.getState().turnPhase).toBe('listening');
      expect(h.controller.getState().micState).toBe('on_device');
    });

    it('does not listen hands-free when the hub did not grant the capability', async () => {
      harness({ autoTurns: false });
      await h.start();
      const state = h.controller.getState();
      expect(state.micState).toBe('mic_off');
      expect(state.error?.message).toContain('not available');
      expect(h.socket().inputStarts).toHaveLength(0);
      expect(h.audio.allTracksStopped).toBe(true);
    });
  });
});
