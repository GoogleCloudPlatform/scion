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

import { beforeAll, describe, expect, it } from 'vitest';

type Posted = {
  type: string;
  generation?: number;
  seq?: number;
  queueDepth?: number;
  durationMs?: number;
  total?: number;
};
interface PlaybackProcessor {
  port: { onmessage: ((e: MessageEvent) => void) | null; posted: Posted[] };
  process(inputs: Float32Array[][], outputs: Float32Array[][]): boolean;
}

const QUANTUM = 128;
// 480 samples at 24 kHz = 20 ms; sampleRate stub is 24 kHz so no resampling.
const FRAME_SAMPLES = 480;

let PlaybackCtor: new (options?: unknown) => PlaybackProcessor;

beforeAll(async () => {
  const g = globalThis as Record<string, unknown>;
  g.sampleRate = 24000;
  g.AudioWorkletProcessor = class {
    port = {
      onmessage: null,
      posted: [] as Posted[],
      postMessage(m: Posted) {
        this.posted.push(m);
      },
    };
  };
  g.registerProcessor = (name: string, ctor: unknown) => {
    if (name === 'scion-voice-playback') PlaybackCtor = ctor as typeof PlaybackCtor;
  };
  await import('./voice-audio-worklet.js');
});

function sendFrame(p: PlaybackProcessor, generation: number, seq: number): void {
  const pcm = new Int16Array(FRAME_SAMPLES).fill(1000);
  p.port.onmessage?.({ data: { type: 'frame', generation, seq, pcm: pcm.buffer } } as MessageEvent);
}

function render(p: PlaybackProcessor, quanta: number): void {
  for (let i = 0; i < quanta; i++) p.process([], [[new Float32Array(QUANTUM)]]);
}

const underruns = (p: PlaybackProcessor) => p.port.posted.filter((m) => m.type === 'underrun');

describe('scion-voice-playback underrun signal', () => {
  it('stays silent at startup before any audio rendered', () => {
    const p = new PlaybackCtor();
    render(p, 10);
    expect(underruns(p)).toHaveLength(0);
  });

  it('signals once when the queue runs dry after audio was playing, then re-arms', () => {
    const p = new PlaybackCtor();
    sendFrame(p, 1, 0);
    sendFrame(p, 1, 1);
    render(p, 20); // 2 frames = 960 samples = 7.5 quanta; remainder is starvation
    expect(underruns(p)).toHaveLength(1);
    expect(p.port.posted.filter((m) => m.type === 'rendered').map((m) => m.seq)).toEqual([0, 1]);

    render(p, 5); // still starved: no repeat
    expect(underruns(p)).toHaveLength(1);

    sendFrame(p, 1, 2); // delayed refill arrives
    render(p, 10);
    expect(underruns(p)).toHaveLength(2);
  });

  it('does not signal after a flush (interruption) even though the queue empties', () => {
    const p = new PlaybackCtor();
    sendFrame(p, 1, 0);
    sendFrame(p, 1, 1);
    render(p, 2);
    p.port.onmessage?.({ data: { type: 'flush', minGeneration: 2 } } as MessageEvent);
    render(p, 10);
    expect(underruns(p)).toHaveLength(0);
  });

  it('tags the signal with the generation of the last rendered frame', () => {
    const p = new PlaybackCtor();
    sendFrame(p, 1, 0);
    render(p, 10);
    sendFrame(p, 3, 0);
    render(p, 10);
    expect(underruns(p).map((m) => m.generation)).toEqual([1, 3]);
  });

  it('carries no audio or content in the message', () => {
    const p = new PlaybackCtor();
    sendFrame(p, 1, 0);
    render(p, 10);
    expect(underruns(p)[0]).toEqual({ type: 'underrun', generation: 1 });
  });
});

describe('scion-voice-playback full-window flush and metrics', () => {
  const FULL_WINDOW = 64;

  function renderOut(p: PlaybackProcessor, quanta: number): Float32Array {
    const all = new Float32Array(quanta * QUANTUM);
    for (let i = 0; i < quanta; i++) {
      const out = new Float32Array(QUANTUM);
      p.process([], [[out]]);
      all.set(out, i * QUANTUM);
    }
    return all;
  }

  it('a flush with a full 64-frame queue silences the very next render quantum', () => {
    const p = new PlaybackCtor();
    for (let seq = 0; seq < FULL_WINDOW; seq++) sendFrame(p, 1, seq);
    expect(renderOut(p, 2).some((v) => v !== 0)).toBe(true);
    const renderedBefore = p.port.posted.filter((m) => m.type === 'rendered').length;
    p.port.onmessage?.({ data: { type: 'flush', minGeneration: 2 } } as MessageEvent);
    const after = renderOut(p, 40);
    expect(after.every((v) => v === 0)).toBe(true);
    expect(p.port.posted.filter((m) => m.type === 'rendered')).toHaveLength(renderedBefore);
    expect(underruns(p)).toHaveLength(0);
  });

  it('plays zero stale frames that arrive after a flush, but plays the new generation', () => {
    const p = new PlaybackCtor();
    for (let seq = 0; seq < FULL_WINDOW; seq++) sendFrame(p, 1, seq);
    renderOut(p, 1);
    p.port.onmessage?.({ data: { type: 'flush', minGeneration: 2 } } as MessageEvent);
    for (let seq = 10; seq < 30; seq++) sendFrame(p, 1, seq); // in-flight stale gen-1 frames
    const stale = renderOut(p, 40);
    expect(stale.every((v) => v === 0)).toBe(true);
    expect(p.port.posted.filter((m) => m.type === 'rendered' && m.seq! >= 10)).toHaveLength(0);
    sendFrame(p, 2, 0);
    expect(renderOut(p, 4).some((v) => v !== 0)).toBe(true);
  });

  it('reports remaining queue depth on each rendered frame', () => {
    const p = new PlaybackCtor();
    for (let seq = 0; seq < 5; seq++) sendFrame(p, 1, seq);
    render(p, 40);
    expect(p.port.posted.filter((m) => m.type === 'rendered').map((m) => m.queueDepth)).toEqual([
      4, 3, 2, 1, 0,
    ]);
  });

  it('counts overflow drops of the 128-frame cap and reports a cumulative total', () => {
    const p = new PlaybackCtor();
    for (let seq = 0; seq < 130; seq++) sendFrame(p, 1, seq);
    expect(p.port.posted.filter((m) => m.type === 'drop').map((m) => m.total)).toEqual([1, 2]);
  });

  it('64 immediate frames overflow nothing', () => {
    const p = new PlaybackCtor();
    for (let seq = 0; seq < FULL_WINDOW; seq++) sendFrame(p, 1, seq);
    expect(p.port.posted.filter((m) => m.type === 'drop')).toHaveLength(0);
  });

  it('posts the measured silent duration once audio resumes after an underrun', () => {
    const p = new PlaybackCtor();
    sendFrame(p, 1, 0);
    render(p, 8); // frame = 480 samples; underrun inside quantum 4
    const gapQuanta = 10;
    render(p, gapQuanta);
    sendFrame(p, 1, 1);
    render(p, 1);
    const gaps = p.port.posted.filter((m) => m.type === 'gap');
    expect(gaps).toHaveLength(1);
    // 480-sample frame ends 32 samples into the 4th quantum, then 4 + 10 fully silent quanta.
    const silentSamples = 4 * QUANTUM - FRAME_SAMPLES + (4 + gapQuanta) * QUANTUM;
    expect(gaps[0].durationMs).toBe(Math.round((silentSamples / 24000) * 1000));
    expect(gaps[0].generation).toBe(1);
  });

  it('a flush discards an open gap and a normal end never reports one', () => {
    const p = new PlaybackCtor();
    sendFrame(p, 1, 0);
    render(p, 10);
    p.port.onmessage?.({ data: { type: 'flush', minGeneration: 2 } } as MessageEvent);
    sendFrame(p, 2, 0);
    render(p, 3);
    expect(p.port.posted.filter((m) => m.type === 'gap')).toHaveLength(0);
  });
});

describe('scion-voice-playback cue then reply rendering', () => {
  const renderedKeys = (p: PlaybackProcessor) =>
    p.port.posted.filter((m) => m.type === 'rendered').map((m) => `${m.generation}:${m.seq}`);

  it('renders a queued cue, then the next generation, when no flush intervenes', () => {
    const p = new PlaybackCtor();
    sendFrame(p, 1, 0); // cue frame, not yet consumed
    sendFrame(p, 2, 0); // reply generation arrives right behind it
    sendFrame(p, 2, 1);
    render(p, 40);
    expect(renderedKeys(p)).toEqual(['1:0', '2:0', '2:1']);
  });

  it('a generation flush before the cue is consumed clips it (why the controller skips it)', () => {
    const p = new PlaybackCtor();
    sendFrame(p, 1, 0);
    p.port.onmessage?.({ data: { type: 'flush', minGeneration: 2 } } as MessageEvent);
    sendFrame(p, 2, 0);
    render(p, 40);
    expect(renderedKeys(p)).toEqual(['2:0']);
  });

  it('an interruption flush still silences queued audio immediately', () => {
    const p = new PlaybackCtor();
    sendFrame(p, 2, 0);
    sendFrame(p, 2, 1);
    p.port.onmessage?.({ data: { type: 'flush', minGeneration: 3 } } as MessageEvent);
    const out = new Float32Array(QUANTUM);
    p.process([], [[out]]);
    expect(out.every((v) => v === 0)).toBe(true);
    expect(renderedKeys(p)).toEqual([]);
  });
});
