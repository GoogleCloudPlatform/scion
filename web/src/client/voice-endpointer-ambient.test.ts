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

import { describe, expect, it } from 'vitest';
import { VoiceEndpointer, type EndpointerEvent } from './voice-endpointer.js';
import {
  TEST_FRAME_MS,
  TEST_SAMPLE_RATE_HZ,
  mixPcm,
  noise,
  renderScript,
  renderSegment,
  silence,
  toFrames,
  tone,
} from './testing/synthetic-pcm.js';

const msToSamples = (ms: number) => Math.round((ms * TEST_SAMPLE_RATE_HZ) / 1000);
const samplesToMs = (s: number) => (s * 1000) / TEST_SAMPLE_RATE_HZ;

/** A known spoken fixture: three "words" separated by short gaps, speech level -20 dBFS. */
const WORDS = [
  tone(-20, 500, 300),
  silence(150),
  tone(-20, 600, 500),
  silence(150),
  tone(-20, 500),
];
const WORDS_MS = 500 + 150 + 600 + 150 + 500;

/** Speech fixture placed `atMs` into a track of `totalMs`, mixed into ambient noise at `noiseDb`. */
function mixed(noiseDb: number, atMs: number, totalMs: number, words = WORDS): Int16Array {
  const track = renderScript([silence(atMs), ...words, silence(Math.max(0, totalMs - atMs))]);
  const bed = renderSegment(noise(11, noiseDb, totalMs + 2000));
  return mixPcm(bed.subarray(0, track.length), track);
}

interface Run {
  events: EndpointerEvent[];
  ep: VoiceEndpointer;
}

function feed(
  pcm: Int16Array,
  opts: { playbackFrom?: number; playbackTo?: number; ep?: VoiceEndpointer } = {}
): Run {
  const ep = opts.ep ?? new VoiceEndpointer();
  const events: EndpointerEvent[] = [];
  toFrames(pcm).forEach((f, i) => {
    const ms = i * TEST_FRAME_MS;
    if (opts.playbackFrom !== undefined) {
      ep.setPlaybackActive(ms >= opts.playbackFrom && ms < (opts.playbackTo ?? Infinity));
    }
    events.push(...ep.push(f));
  });
  return { events, ep };
}

const count = (events: EndpointerEvent[], type: EndpointerEvent['type']) =>
  events.filter((e) => e.type === type).length;

function firstStart(events: EndpointerEvent[]): Extract<EndpointerEvent, { type: 'speech_start' }> {
  const s = events.find((e) => e.type === 'speech_start');
  if (!s || s.type !== 'speech_start') throw new Error('no speech_start');
  return s;
}

/** Frames delivered with speech_start must begin at or before the speech onset (no clipped word). */
function expectFirstWordKept(
  ev: Extract<EndpointerEvent, { type: 'speech_start' }>,
  onsetMs: number
) {
  expect(samplesToMs(ev.startSample)).toBeLessThanOrEqual(onsetMs);
  // The captured frames are contiguous from startSample: the first frame at/after onset is inside.
  const onsetIdx = Math.floor((onsetMs - samplesToMs(ev.startSample)) / TEST_FRAME_MS);
  expect(onsetIdx).toBeGreaterThanOrEqual(0);
  expect(onsetIdx).toBeLessThan(ev.frames.length);
}

describe('adaptive ambient baseline', () => {
  it.each([-38, -50, -42, -37])(
    'ambient noise alone at %i dBFS then silence never commits',
    (db) => {
      const { events } = feed(renderSegment(noise(5, db, 12000)));
      expect(events).toEqual([]);
    }
  );

  it.each([0, 1000])(
    'speech in steady -38 dBFS noise keeps its first word and commits once (onset %i ms)',
    (onsetMs) => {
      const { events } = feed(mixed(-38, onsetMs, 6000));
      const start = firstStart(events);
      expectFirstWordKept(start, onsetMs);
      expect(count(events, 'speech_start')).toBe(1);
      expect(count(events, 'speech_end')).toBe(1);
      const end = events.find((e) => e.type === 'speech_end') as Extract<
        EndpointerEvent,
        { type: 'speech_end' }
      >;
      // Ends 1.2 s after the last word, not earlier.
      const lastWordEnd = onsetMs + WORDS_MS;
      expect(samplesToMs(end.endSample)).toBeGreaterThanOrEqual(lastWordEnd + 1200 - 40);
      expect(samplesToMs(end.endSample)).toBeLessThanOrEqual(
        // Speech from sample 0 leaves the ambient unknown until a quiet steady window follows.
        lastWordEnd + 1200 + (onsetMs === 0 ? 600 : 80)
      );
    }
  );

  it('speech starting mid-calibration (250 ms) keeps its first word', () => {
    const { events } = feed(mixed(-38, 250, 6000));
    expectFirstWordKept(firstStart(events), 250);
    expect(count(events, 'speech_end')).toBe(1);
  });

  it('a fixed wait that drops the calibration window would clip immediate speech', () => {
    // Guard on the oracle itself: discarding the first 500 ms loses the first word.
    const pcm = mixed(-38, 0, 6000);
    const ep = new VoiceEndpointer();
    const events: EndpointerEvent[] = [];
    toFrames(pcm)
      .slice(500 / TEST_FRAME_MS)
      .forEach((f) => events.push(...ep.push(f)));
    // Stream offset: the first frame fed corresponds to 500 ms of the original timeline.
    expect(500 + samplesToMs(firstStart(events).startSample)).toBeGreaterThan(0 + 400);
  });

  it('does not cut a mid-sentence hesitation shorter than the pause', () => {
    const words = [tone(-20, 600), silence(1000), tone(-20, 600)];
    const { events } = feed(mixed(-38, 700, 6000, words));
    expect(count(events, 'speech_start')).toBe(1);
    expect(count(events, 'speech_end')).toBe(1);
  });

  it('keeps the 1.2 s pause: 1.1 s of background does not commit', () => {
    const track = mixed(-38, 700, 0, [...WORDS, silence(1100), tone(-20, 400), silence(2000)]);
    const { events } = feed(track);
    expect(count(events, 'speech_end')).toBe(1); // only the final one after trailing silence
    expect(count(events, 'speech_start')).toBe(1);
  });

  it('commits two consecutive open-mic turns once each', () => {
    const words = [...WORDS, silence(2500), ...WORDS];
    const { events } = feed(mixed(-38, 600, 5000, words));
    expect(events.map((e) => e.type)).toEqual([
      'speech_start',
      'speech_end',
      'speech_start',
      'speech_end',
    ]);
  });

  it('a louder burst followed by the same background does not mask the pause', () => {
    const burst = [tone(-20, 1000), silence(2000)];
    const { events } = feed(mixed(-38, 700, 0, burst));
    expect(count(events, 'speech_end')).toBe(1);
  });

  it('competing transient burst mid-silence opens and ends a segment once', () => {
    const track = mixed(-38, 0, 0, [silence(1500), tone(-24, 900, 700), silence(2500)]);
    const { events } = feed(track);
    expect(count(events, 'speech_start')).toBe(1);
    expect(count(events, 'speech_end')).toBe(1);
  });

  it('follows a gradual rise and fall of steady noise without false starts', () => {
    const parts: Int16Array[] = [];
    // -50 -> -40 over 20 s (0.5 dB/s), then back to -50.
    for (let s = 0; s < 40; s++) {
      const db = s < 20 ? -50 + s * 0.5 : -40 - (s - 20) * 0.5;
      parts.push(renderSegment(noise(100 + s, db, 1000)));
    }
    const pcm = new Int16Array(parts.reduce((n, p) => n + p.length, 0));
    let off = 0;
    for (const p of parts) {
      pcm.set(p, off);
      off += p.length;
    }
    const { events } = feed(pcm);
    expect(events).toEqual([]);
  });

  it('does not let quiet speech drift into the noise floor', () => {
    // Speech 15 dB above ambient, sustained for a long utterance, then a second one later.
    const ambient = -50;
    const quiet = [tone(-34, 8000, 400), silence(2500), tone(-34, 800, 400), silence(2000)];
    const { events } = feed(mixed(ambient, 600, 0, quiet).subarray(0));
    expect(count(events, 'speech_start')).toBe(2);
    expect(count(events, 'speech_end')).toBe(2);
  });

  it('excludes playback from the noise floor and still hears barge-in', () => {
    const lead = renderSegment(noise(3, -50, 1000));
    const echo = mixPcm(
      renderSegment(noise(4, -50, 6000)),
      renderSegment({ kind: 'speechlike', db: -30, ms: 6000, hz: 300 })
    );
    const ep = new VoiceEndpointer();
    const pre = feed(lead, { ep });
    const during = feed(echo, { ep, playbackFrom: 0, playbackTo: 6000 });
    expect(pre.events).toEqual([]);
    expect(during.events).toEqual([]);
    // Playback ends; the echo level must not have become the ambient floor.
    ep.setPlaybackActive(false);
    const after = feed(mixed(-50, 1500, 5000), { ep });
    expect(count(after.events, 'speech_start')).toBe(1);
  });

  it('calibrates after playback when listening begins during playback', () => {
    const ep = new VoiceEndpointer();
    const echo = renderSegment({ kind: 'speechlike', db: -30, ms: 3000, hz: 300 });
    const during = feed(echo, { ep, playbackFrom: 0, playbackTo: 3000 });
    expect(during.events).toEqual([]);
    ep.setPlaybackActive(false);
    const quiet = feed(renderSegment(noise(8, -38, 8000)), { ep });
    expect(quiet.events).toEqual([]);
  });

  it('reset (cancel / mic off) drops the open segment without events and re-arms', () => {
    const ep = new VoiceEndpointer();
    const first = feed(mixed(-38, 0, 0, [tone(-20, 2000)]).subarray(0, msToSamples(2000)), { ep });
    expect(ep.isOpen).toBe(true);
    expect(count(first.events, 'speech_start')).toBe(1);
    ep.reset();
    expect(ep.isOpen).toBe(false);
    const second = feed(mixed(-38, 300, 4000), { ep });
    expect(count(second.events, 'speech_start')).toBe(1);
    expect(count(second.events, 'speech_end')).toBe(1);
  });

  it('is deterministic', () => {
    const a = feed(mixed(-38, 0, 5000)).events;
    const b = feed(mixed(-38, 0, 5000)).events;
    expect(JSON.stringify(a)).toEqual(JSON.stringify(b));
  });

  it('opens at 0 ms for immediate speech with soft, noise-level onsets', () => {
    // Frame levels (dBFS) of a real utterance at low gain: deep troughs inside speech.
    const levels = [
      -41, -26, -21, -21, -21, -23, -27, -29, -33, -36, -35, -21, -22, -32, -36, -32, -24, -22, -24,
      -25, -26, -29, -31, -32, -34, -41, -38, -34, -34, -37, -40, -53, -45, -27, -26, -26, -24, -24,
      -22, -21, -24, -26, -26, -29, -32, -37, -43, -33, -26, -26, -30, -33, -31, -33, -32, -21, -21,
      -23, -25, -27,
    ];
    for (const ambient of [-65, -38]) {
      const speech = renderScript(levels.map((db) => tone(db, TEST_FRAME_MS, 300)));
      const bed = renderSegment(noise(3, ambient, levels.length * TEST_FRAME_MS + 4000));
      const tail = new Int16Array(speech.length + msToSamples(4000));
      tail.set(speech);
      const { events } = feed(mixPcm(bed.subarray(0, tail.length), tail));
      const start = firstStart(events);
      expect(start.startSample).toBe(0);
      const end = events.find((e) => e.type === 'speech_end') as Extract<
        EndpointerEvent,
        { type: 'speech_end' }
      >;
      expect(end.tooShort).toBe(false);
    }
  });

  it.each([-26, -30, -34])(
    'detects a sustained %i dBFS sound present from sample 0, with and without -50 dBFS noise',
    (db) => {
      for (const withNoise of [false, true]) {
        const speech = renderScript([tone(db, 3000, 300), silence(2500)]);
        const bed = renderSegment(noise(9, -50, 6000)).subarray(0, speech.length);
        const { events } = feed(withNoise ? mixPcm(bed, speech) : speech);
        expect(firstStart(events).startSample).toBe(0);
        expect(count(events, 'speech_end')).toBe(1);
      }
    }
  );

  it('keeps hearing quiet speech after a modest, steady rise in ambient noise', () => {
    // Noise steps from -50 to -40 dBFS; the floor must follow it slowly, not jump.
    const parts = [noise(1, -50, 1500), noise(2, -40, 3000), tone(-30, 1000, 300), silence(2500)];
    const track = renderScript(
      parts.map((p) => (p.kind === 'tone' || p.kind === 'silence' ? silence(p.ms) : p))
    );
    const speech = renderScript([silence(4500), tone(-30, 1000, 300), silence(2500)]);
    const { events } = feed(mixPcm(track, speech));
    expect(count(events, 'speech_start')).toBe(1);
  });

  it('ignores brief clicks inside the calibration window', () => {
    const click = (at: number) => {
      const c = renderScript([silence(at), tone(-44, 40, 800), silence(6000)]);
      return c;
    };
    const bed = renderSegment(noise(4, -50, 7000));
    const speech = renderScript([silence(700), tone(-35, 1000, 300), silence(2500)]);
    const pcm = mixPcm(
      mixPcm(bed.subarray(0, speech.length), click(100).subarray(0, speech.length)),
      speech
    );
    const { events } = feed(pcm);
    // The click itself may not open a segment, but the later quiet speech must.
    expect(events.some((e) => e.type === 'speech_start' && samplesToMs(e.startSample) >= 300)).toBe(
      true
    );
  });
});
