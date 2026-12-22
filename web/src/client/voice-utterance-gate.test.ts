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
import {
  UtteranceGate,
  VoiceOutbox,
  type OutboxOp,
  type OutboxSink,
} from './voice-utterance-gate.js';

function makeSink() {
  const wire: string[] = [];
  const sink: OutboxSink = {
    start: (u, s) => (wire.push(`start:${u}:${s}`), true),
    frame: (s, seq) => (wire.push(`frame:${s}:${seq}`), true),
    end: (u, _s, d, r) => (wire.push(`end:${u}:${d}:${r}`), true),
  };
  return { wire, sink };
}

const frame = (tag: number) => new Uint8Array([tag, 0]);

function setup(opts: { ready?: boolean; clock?: { t: number } } = {}) {
  const clock = opts.clock ?? { t: 0 };
  const { wire, sink } = makeSink();
  const outbox = new VoiceOutbox(sink, { now: () => clock.t });
  let n = 0;
  const gate = new UtteranceGate(outbox, () => ({ utteranceId: `u${++n}`, streamId: n }));
  if (opts.ready !== false) outbox.setReady(true);
  return { wire, outbox, gate, clock };
}

describe('UtteranceGate', () => {
  it('lets only the first of racing commits through', () => {
    const { wire, gate } = setup();
    gate.begin([frame(1)]);
    expect(gate.commit('endpoint')?.disposition).toBe('commit');
    expect(gate.commit('stop')).toBeNull();
    expect(gate.discard('cancel')).toBeNull();
    expect(wire.filter((w) => w.startsWith('end:'))).toEqual(['end:u1:commit:eof']);
  });

  it('uses the stop reason for explicit finishes', () => {
    const { wire, gate } = setup();
    gate.begin([]);
    gate.commit('stop');
    expect(wire[wire.length - 1]).toBe('end:u1:commit:stop');
  });

  it('allows a new utterance only after the previous one ended', () => {
    const { gate } = setup();
    expect(gate.begin([])).not.toBeNull();
    expect(gate.begin([])).toBeNull();
    gate.commit('endpoint');
    expect(gate.begin([])?.utteranceId).toBe('u2');
  });

  it('keeps start, pre-roll and live frames in order with contiguous sequence numbers', () => {
    const { wire, gate } = setup();
    gate.begin([frame(1), frame(2)]);
    gate.append(frame(3));
    gate.commit('endpoint');
    expect(wire).toEqual([
      'start:u1:1',
      'frame:1:0',
      'frame:1:1',
      'frame:1:2',
      'end:u1:commit:eof',
    ]);
  });

  it('sends nothing for a discarded utterance whose start never reached the wire', () => {
    const { wire, gate, outbox } = setup({ ready: false });
    gate.begin([frame(1), frame(2)]);
    gate.append(frame(3));
    gate.discard('cancel');
    outbox.setReady(true);
    expect(wire).toEqual([]);
  });

  it('sends one discard end when the start was already written', () => {
    const { wire, gate } = setup();
    gate.begin([frame(1)]);
    gate.discard('mic_off');
    expect(wire).toEqual(['start:u1:1', 'frame:1:0', 'end:u1:discard:cancel']);
    expect(gate.discard('cancel')).toBeNull();
  });

  it('writes nothing on discard after transport loss', () => {
    const { wire, gate } = setup();
    gate.begin([frame(1)]);
    const before = wire.length;
    gate.discard('transport_lost');
    expect(wire.length).toBe(before);
  });

  it('never withdraws an utterance that was already committed', () => {
    const { wire, gate, outbox } = setup({ ready: false });
    gate.begin([frame(1)]);
    gate.commit('endpoint');
    outbox.abort('u1', 'cancel', true);
    outbox.setReady(true);
    expect(wire).toEqual(['start:u1:1', 'frame:1:0', 'end:u1:commit:eof']);
  });

  it('rejects frames beyond the backlog bound instead of dropping silently', () => {
    const { gate } = setup({ ready: false });
    gate.begin([]);
    let accepted = 0;
    for (let i = 0; i < 600; i++) if (gate.append(frame(i & 255))) accepted++;
    expect(accepted).toBe(500);
  });
});

describe('VoiceOutbox pacing', () => {
  it('never writes more than the burst at once and then follows the sustained rate', () => {
    const { wire, outbox, gate, clock } = setup({ ready: false });
    gate.begin([]);
    for (let i = 0; i < 95; i++) gate.append(frame(i));
    gate.commit('endpoint');
    outbox.setReady(true);
    const frames = () => wire.filter((w) => w.startsWith('frame:')).length;
    expect(frames()).toBe(40);
    clock.t += 1000;
    outbox.drain();
    expect(frames()).toBe(80);
    clock.t += 150;
    outbox.drain();
    expect(frames()).toBe(95);
    expect(wire[wire.length - 1]).toBe('end:u1:commit:eof');
  });

  it('an unpaced sender would exceed the burst the paced one respects', () => {
    const wire: string[] = [];
    // Control: raise the burst to the backlog size, as an unpaced flush would behave.
    const unpaced = new VoiceOutbox(
      {
        start: () => true,
        frame: () => (wire.push('f'), true),
        end: () => true,
      },
      { now: () => 0, burstFrames: 1000, framesPerSecond: 1000 }
    );
    unpaced.setReady(true);
    unpaced.enqueue({ kind: 'start', utteranceId: 'x', streamId: 1 });
    for (let i = 0; i < 95; i++) {
      unpaced.enqueue({ kind: 'frame', utteranceId: 'x', streamId: 1, sequence: i, pcm: frame(1) });
    }
    expect(wire.length).toBeGreaterThan(40);
  });

  it('keeps frames behind the pending backlog in order', () => {
    const { wire, outbox, gate, clock } = setup({ ready: false });
    gate.begin([]);
    for (let i = 0; i < 60; i++) gate.append(frame(i));
    outbox.setReady(true);
    gate.append(frame(200));
    clock.t += 2000;
    outbox.drain();
    const seqs = wire.filter((w) => w.startsWith('frame:')).map((w) => Number(w.split(':')[2]));
    expect(seqs).toEqual(Array.from({ length: 61 }, (_, i) => i));
  });

  it('reports a failed write once and keeps the operation queued', () => {
    const ops: OutboxOp[] = [];
    let failures = 0;
    const outbox = new VoiceOutbox(
      {
        start: () => false,
        frame: () => true,
        end: () => true,
      },
      { now: () => 0 }
    );
    outbox.onSendFailure = () => failures++;
    outbox.onSent = (op) => ops.push(op);
    outbox.setReady(true);
    outbox.enqueue({ kind: 'start', utteranceId: 'u1', streamId: 1 });
    expect(failures).toBe(1);
    expect(ops).toEqual([]);
    expect(outbox.isEmpty).toBe(false);
  });
});
