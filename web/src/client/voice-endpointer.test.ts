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
import { describe, expect, it } from 'vitest';
import {
  VoiceEndpointer,
  frameLevelDb,
  type EndpointerEvent,
  type EndpointerOptions,
} from './voice-endpointer.js';
import {
  TEST_FRAME_MS,
  TEST_SAMPLE_RATE_HZ,
  mixPcm,
  noise,
  renderScript,
  renderSegment,
  scriptFrames,
  silence,
  toFrames,
  tone,
  type PcmSegment,
} from './testing/synthetic-pcm.js';

// Vitest runs from the web/ package root.
const VECTORS_URL = resolve(process.cwd(), 'src/client/voice-endpointer.vectors.json');

interface VectorEvent {
  type: string;
  atMs: number;
  voicedMs?: number;
  tooShort?: boolean;
}
interface VectorCase {
  name: string;
  options?: Partial<EndpointerOptions>;
  script: PcmSegment[];
  events: VectorEvent[];
}

function run(
  script: readonly PcmSegment[],
  options: Partial<EndpointerOptions> = {}
): EndpointerEvent[] {
  const ep = new VoiceEndpointer(options);
  const events: EndpointerEvent[] = [];
  for (const f of scriptFrames(script)) events.push(...ep.push(f));
  return events;
}

function summarize(events: readonly EndpointerEvent[]): VectorEvent[] {
  const ms = (s: number) => Math.round((s * 1000) / TEST_SAMPLE_RATE_HZ);
  return events.map((e) => {
    switch (e.type) {
      case 'speech_start':
        return { type: e.type, atMs: ms(e.startSample) };
      case 'speech_end':
        return {
          type: e.type,
          atMs: ms(e.endSample),
          voicedMs: Math.round(e.voicedMs),
          tooShort: e.tooShort,
        };
      default:
        return { type: e.type, atMs: ms(e.atSample) };
    }
  });
}

const speech = (ms: number) => tone(-20, ms);

describe('frameLevelDb', () => {
  it('reports the rms level of a sine in dBFS', () => {
    const frames = scriptFrames([tone(-20, 100)]);
    expect(frameLevelDb(frames[2])).toBeGreaterThan(-20.5);
    expect(frameLevelDb(frames[2])).toBeLessThan(-19.5);
  });
  it('reports very low for digital silence', () => {
    expect(frameLevelDb(scriptFrames([silence(40)])[0])).toBeLessThan(-100);
  });
});

describe('VoiceEndpointer', () => {
  it('ends a segment exactly at the trailing-silence threshold, not before', () => {
    const before = run([silence(200), speech(1500), silence(1180), speech(100)]);
    expect(before.filter((e) => e.type === 'speech_end')).toHaveLength(0);
    const at = run([silence(200), speech(1500), silence(1200)]);
    expect(at.filter((e) => e.type === 'speech_end')).toHaveLength(1);
    const justShort = run([silence(200), speech(1500), silence(1180)]);
    expect(justShort.filter((e) => e.type === 'speech_end')).toHaveLength(0);
  });

  it('keeps one segment across a pause shorter than the end silence', () => {
    const events = run([silence(200), speech(1500), silence(700), speech(1200), silence(1500)]);
    expect(events.map((e) => e.type)).toEqual(['speech_start', 'speech_end']);
    const end = events[1] as Extract<EndpointerEvent, { type: 'speech_end' }>;
    expect(end.longestInteriorSilenceMs).toBeGreaterThanOrEqual(680);
    expect(end.longestInteriorSilenceMs).toBeLessThanOrEqual(1200);
  });

  it('emits two segments for two spoken turns separated by a long pause', () => {
    const events = run([speech(1500), silence(1500), speech(1200), silence(1500)]);
    expect(events.map((e) => e.type)).toEqual([
      'speech_start',
      'speech_end',
      'speech_start',
      'speech_end',
    ]);
  });

  it('never starts a segment on background noise', () => {
    expect(run([noise(7, -50, 8000)])).toEqual([]);
    expect(run([noise(9, -47, 8000)]).filter((e) => e.type === 'speech_start')).toEqual([]);
  });

  it('includes pre-roll before the first voiced frame', () => {
    const events = run([silence(1000), speech(1000), silence(1500)]);
    const start = events[0] as Extract<EndpointerEvent, { type: 'speech_start' }>;
    // Speech begins at 1000 ms; at most 400 ms of pre-roll is retained.
    const startMs = (start.startSample * 1000) / TEST_SAMPLE_RATE_HZ;
    expect(startMs).toBeGreaterThanOrEqual(600);
    expect(startMs).toBeLessThanOrEqual(1000);
    expect(start.frames.length * TEST_FRAME_MS).toBeGreaterThanOrEqual(200);
  });

  it('flags a very short burst as too short instead of a turn', () => {
    const events = run([silence(400), speech(260), silence(1500)]);
    const end = events.find((e) => e.type === 'speech_end') as Extract<
      EndpointerEvent,
      { type: 'speech_end' }
    >;
    expect(end?.tooShort).toBe(true);
    expect(run([silence(400), speech(100), silence(1500)])).toEqual([]);
  });

  it('warns then stops an unbroken segment without re-arming', () => {
    const ep = new VoiceEndpointer({ warnMs: 2000, stopMs: 3000 });
    const events: EndpointerEvent[] = [];
    for (const f of scriptFrames([speech(5000), silence(2000), speech(1000)])) {
      events.push(...ep.push(f));
    }
    expect(events.map((e) => e.type)).toEqual(['speech_start', 'long_warning', 'too_long']);
    expect(ep.isStopped).toBe(true);
  });

  it('does not start on playback leakage but starts on louder genuine speech', () => {
    const leak = (db: number, delayMs: number, ms: number): Int16Array => {
      const lead = renderSegment(noise(3, -55, delayMs));
      const body = renderSegment({ kind: 'speechlike', db, ms: ms - delayMs, hz: 300 });
      const out = new Int16Array(lead.length + body.length);
      out.set(lead);
      out.set(body, lead.length);
      return out;
    };
    for (const [db, delay] of [
      [-35, 40],
      [-28, 80],
      [-20, 120],
    ] as const) {
      const ep = new VoiceEndpointer();
      ep.setPlaybackActive(true);
      const events: EndpointerEvent[] = [];
      for (const f of toFrames(leak(db, delay, 6000))) events.push(...ep.push(f));
      expect(events).toEqual([]);
    }
    const ep = new VoiceEndpointer();
    ep.setPlaybackActive(true);
    const leakPcm = leak(-28, 80, 4000);
    const user = renderSegment(tone(-14, 4000, 700));
    const userDelayed = new Int16Array(leakPcm.length);
    userDelayed.set(user.subarray(0, leakPcm.length - 2400), 2400);
    // User joins after 2 s of leakage-only audio.
    const gated = new Int16Array(leakPcm.length);
    const from = (2000 * TEST_SAMPLE_RATE_HZ) / 1000;
    gated.set(userDelayed.subarray(from), from);
    const events: EndpointerEvent[] = [];
    for (const f of toFrames(mixPcm(leakPcm, gated))) events.push(...ep.push(f));
    expect(events.filter((e) => e.type === 'speech_start')).toHaveLength(1);
  });

  it('is deterministic for identical input', () => {
    const script = [speech(900), silence(1500)];
    expect(summarize(run(script))).toEqual(summarize(run(script)));
  });

  it('renders scripts with the expected length', () => {
    expect(renderScript([speech(100), silence(100)]).length).toBe(4800);
  });
});

describe('endpointer golden vectors', () => {
  const doc = JSON.parse(readFileSync(VECTORS_URL, 'utf8')) as {
    version: number;
    cases: VectorCase[];
  };

  it('has the cases a port must match', () => {
    expect(doc.version).toBe(1);
    expect(doc.cases.length).toBeGreaterThanOrEqual(6);
  });

  for (const c of doc.cases) {
    it(`matches vector: ${c.name}`, () => {
      expect(summarize(run(c.script, c.options))).toEqual(c.events);
    });
  }

  it.skipIf(!process.env.UPDATE_ENDPOINTER_VECTORS)('regenerates vectors', () => {
    for (const c of doc.cases) c.events = summarize(run(c.script, c.options));
    writeFileSync(VECTORS_URL, JSON.stringify(doc, null, 2) + '\n');
  });
});
