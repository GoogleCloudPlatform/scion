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

type Posted = { type: string; generation?: number; seq?: number };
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
